package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake is a table that honours only the exact expressions forget writes, and
// pages its scan one matching row at a time.
type fake struct {
	rows    map[string]item // "pk|sk"
	deleted []string
	failAt  int   // fail this delete, counting from 1
	scanErr error // fail the scan after its first page
}

func s(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func key(it item) string { return str(it["pk"]) + "|" + str(it["sk"]) }

func (f *fake) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	if aws.ToString(in.FilterExpression) != "pk = :user OR #o = :sub OR begins_with(pk, :stats)" || in.ExpressionAttributeNames["#o"] != "owner" ||
		aws.ToString(in.TableName) != "t" || !aws.ToBool(in.ConsistentRead) {
		panic("unexpected scan")
	}
	if f.scanErr != nil && in.ExclusiveStartKey != nil {
		return nil, f.scanErr
	}
	v := in.ExpressionAttributeValues
	for _, k := range slices.Sorted(maps.Keys(f.rows)) {
		it := f.rows[k]
		if in.ExclusiveStartKey != nil && k <= key(in.ExclusiveStartKey) {
			continue
		}
		pk := str(it["pk"])
		if pk == str(v[":user"]) || str(it["owner"]) == str(v[":sub"]) || strings.HasPrefix(pk, str(v[":stats"])) {
			return &dynamodb.ScanOutput{Items: []item{it}, LastEvaluatedKey: item{"pk": it["pk"], "sk": it["sk"]}}, nil
		}
	}
	return &dynamodb.ScanOutput{}, nil
}

func (f *fake) DeleteItem(_ context.Context, in *dynamodb.DeleteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if aws.ToString(in.TableName) != "t" {
		panic("unexpected table")
	}
	if f.failAt > 0 && len(f.deleted)+1 == f.failAt {
		return nil, errors.New("throttled")
	}
	k := key(in.Key)
	switch aws.ToString(in.ConditionExpression) {
	case "":
	case "attribute_not_exists(pk) OR #o = :sub":
		if it, ok := f.rows[k]; ok && str(it["owner"]) != str(in.ExpressionAttributeValues[":sub"]) {
			return nil, &types.ConditionalCheckFailedException{}
		}
	default:
		panic("unexpected condition")
	}
	delete(f.rows, k)
	f.deleted = append(f.deleted, k)
	return &dynamodb.DeleteItemOutput{}, nil
}

// person is every kind of row the service writes for one user.
func person(sub, pixel string) []item {
	n := &types.AttributeValueMemberN{Value: "20"}
	return []item{
		{"pk": s("USER#" + sub), "sk": s("ROLL#01A"), "doc": s(`{"roll_id":"01A","result":{"total":7}}`), "ttl": n},
		{"pk": s("USER#" + sub), "sk": s("LUCK#d20"), "n": n, "f3": n},
		{"pk": s("USER#" + sub), "sk": s("HOOK"), "hash": s("h-" + sub)},
		{"pk": s("USER#" + sub), "sk": s("DEVICE#" + pixel), "name": s("Red"), "sides": n,
			"binding": &types.AttributeValueMemberM{Value: item{"app": s("lets-roll"), "game_id": s("9")}}},
		{"pk": s("HOOK#h-" + sub), "sk": s("HOOK"), "owner": s(sub)},
		{"pk": s("DEVICE#" + pixel), "sk": s("DEVICE"), "owner": s(sub), "sides": n},
		{"pk": s("DEVSTATS#" + pixel + "#d20"), "sk": s("DAY#2026-12-30"), "n": n},
		{"pk": s("DEVSTATS#" + pixel + "#d6"), "sk": s("DAY#2026-12-29"), "n": n}, // registered as a d6 before
	}
}

func table(items ...item) *fake {
	f := &fake{rows: map[string]item{}}
	for _, it := range items {
		f.rows[key(it)] = it
	}
	return f
}

// others are rows no one's request may touch: a second person whose sub and
// pixel start with the first's, a released Pixel's counts, the public totals.
func others() []item {
	n := &types.AttributeValueMemberN{Value: "1"}
	return append(person("10", "px1b"),
		item{"pk": s("DEVSTATS#released#d20"), "sk": s("DAY#2026-12-01"), "n": n},
		item{"pk": s("STATS#d20#quantum"), "sk": s("DAY#2026-12-30"), "n": n},
		item{"pk": s("SEQ#d20#quantum#2026-12-30"), "sk": s("i#000000"), "n": n},
		item{"pk": s("ENTROPY_LEVEL"), "sk": s("LEVEL"), "level": n},
	)
}

func TestListReadsOnlyAndPrintsEverything(t *testing.T) {
	f := table(append(person("1", "px1"), others()...)...)
	before := maps.Clone(f.rows)
	var out, errOut bytes.Buffer
	if err := forget(context.Background(), f, "t", "1", false, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 0 || !reflect.DeepEqual(f.rows, before) {
		t.Fatalf("listing deleted %v", f.deleted)
	}
	var got []map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, m := range got {
		keys = append(keys, m["pk"].(string)+"|"+m["sk"].(string))
		switch m["sk"] {
		case "ROLL#01A":
			if m["doc"].(map[string]any)["result"].(map[string]any)["total"] != 7.0 {
				t.Errorf("roll doc = %v", m["doc"])
			}
		case "DEVICE#px1":
			if m["binding"].(map[string]any)["game_id"] != "9" || m["sides"] != 20.0 {
				t.Errorf("device = %v", m)
			}
		}
	}
	want := []string{}
	for _, it := range person("1", "px1") {
		want = append(want, key(it))
	}
	slices.Sort(keys)
	slices.Sort(want)
	if !slices.Equal(keys, want) {
		t.Errorf("listed %v\nwant %v", keys, want)
	}
	const counts = "sub 1: found 8 map[DEVICE:1 DEVSTATS:2 HOOK:1 USER/DEVICE:1 USER/HOOK:1 USER/LUCK:1 USER/ROLL:1]\n"
	if errOut.String() != counts {
		t.Errorf("stderr = %q, want %q", errOut.String(), counts)
	}
}

func TestDeleteForgetsOnePersonOnly(t *testing.T) {
	f := table(append(person("1", "px1"), others()...)...)
	var out, errOut bytes.Buffer
	if err := forget(context.Background(), f, "t", "1", true, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	if want := table(others()...).rows; !reflect.DeepEqual(f.rows, want) {
		t.Errorf("left %v\nwant %v", slices.Sorted(maps.Keys(f.rows)), slices.Sorted(maps.Keys(want)))
	}
	if first, last := f.deleted[0], f.deleted[len(f.deleted)-1]; first != "HOOK#h-1|HOOK" || last != "DEVICE#px1|DEVICE" {
		t.Errorf("deleted %s first and %s last", first, last)
	}
	if out.Len() != 0 || strings.Contains(errOut.String(), "Red") {
		t.Errorf("-delete printed the person's data: %s%s", out.String(), errOut.String())
	}
}

func TestDeleteAgainAfterAFailure(t *testing.T) {
	for n := 1; n <= len(person("1", "px1")); n++ {
		f := table(append(person("1", "px1"), others()...)...)
		f.failAt = n
		if err := forget(context.Background(), f, "t", "1", true, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatalf("failure at delete %d wasn't reported", n)
		}
		f.failAt = 0
		if err := forget(context.Background(), f, "t", "1", true, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if want := table(others()...).rows; !reflect.DeepEqual(f.rows, want) {
			t.Errorf("after failing at %d, left %v", n, slices.Sorted(maps.Keys(f.rows)))
		}
	}
}

func TestDeleteLeavesALockSomeoneElseTook(t *testing.T) {
	f := table(person("1", "px1")...)
	db := &stolen{fake: f}
	if err := forget(context.Background(), db, "t", "1", true, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Error("no error")
	}
	if str(f.rows["DEVICE#px1|DEVICE"]["owner"]) != "10" {
		t.Error("deleted another person's lock")
	}
}

type stolen struct{ *fake }

func (f *stolen) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	f.rows["DEVICE#px1|DEVICE"] = item{"pk": s("DEVICE#px1"), "sk": s("DEVICE"), "owner": s("10")}
	return f.fake.DeleteItem(ctx, in, o...)
}

func TestAFailedScanDeletesAndListsNothing(t *testing.T) {
	for _, del := range []bool{false, true} {
		f := table(person("1", "px1")...)
		f.scanErr = errors.New("throttled")
		var out bytes.Buffer
		if err := forget(context.Background(), f, "t", "1", del, &out, &bytes.Buffer{}); !errors.Is(err, f.scanErr) {
			t.Errorf("delete=%v: err = %v", del, err)
		}
		if out.Len() != 0 || len(f.deleted) != 0 {
			t.Errorf("delete=%v: printed %q, deleted %v", del, out.String(), f.deleted)
		}
	}
}

func TestListRefusesATypeItCantPrint(t *testing.T) {
	flag := &types.AttributeValueMemberBOOL{Value: true}
	for _, x := range []types.AttributeValue{flag, &types.AttributeValueMemberM{Value: item{"y": flag}}} {
		f := table(item{"pk": s("USER#1"), "sk": s("ROLL#1"), "x": x})
		if err := forget(context.Background(), f, "t", "1", false, &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Errorf("no error for %T", x)
		}
	}
}

func TestListPrintsADocThatIsntJSONAsText(t *testing.T) {
	f := table(item{"pk": s("USER#1"), "sk": s("ROLL#1"), "doc": s("{broken")})
	var out bytes.Buffer
	if err := forget(context.Background(), f, "t", "1", false, &out, &bytes.Buffer{}); err != nil || !strings.Contains(out.String(), `"{broken"`) {
		t.Errorf("err %v, printed %s", err, out.String())
	}
}
