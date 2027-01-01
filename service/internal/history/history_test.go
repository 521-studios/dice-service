package history

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake keeps rows per pk and answers Query the way DynamoDB does: sk order
// per ScanIndexForward, after ExclusiveStartKey, Limit rows read, then the
// filter. It honours only the exact condition and filter the store relies on,
// so a changed expression stops being enforced and the tests fail.
type fake struct {
	rows map[string]map[string]map[string]types.AttributeValue
	err  error
}

func s(v types.AttributeValue) string { return v.(*types.AttributeValueMemberS).Value }
func n(v types.AttributeValue) int64 {
	x, _ := strconv.ParseInt(v.(*types.AttributeValueMemberN).Value, 10, 64)
	return x
}

func (f *fake) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	pk, sk := s(in.Item["pk"]), s(in.Item["sk"])
	if f.rows[pk] == nil {
		f.rows[pk] = map[string]map[string]types.AttributeValue{}
	}
	if old, dup := f.rows[pk][sk]; dup && aws.ToString(in.ConditionExpression) == "attribute_not_exists(pk)" {
		e := &types.ConditionalCheckFailedException{}
		if in.ReturnValuesOnConditionCheckFailure == types.ReturnValuesOnConditionCheckFailureAllOld {
			e.Item = old
		}
		return nil, e
	}
	f.rows[pk][sk] = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

func (f *fake) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	if !aws.ToBool(in.ConsistentRead) {
		return nil, errors.New("fake: an eventually consistent read could miss the roll")
	}
	return &dynamodb.GetItemOutput{Item: f.rows[s(in.Key["pk"])][s(in.Key["sk"])]}, nil
}

func (f *fake) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	pk := s(in.ExpressionAttributeValues[":pk"])
	now := n(in.ExpressionAttributeValues[":now"])
	var sks []string
	for sk := range f.rows[pk] {
		sks = append(sks, sk)
	}
	desc := in.ScanIndexForward != nil && !*in.ScanIndexForward // DynamoDB defaults to ascending
	sort.Strings(sks)
	if desc {
		slices.Reverse(sks)
	}
	if in.ExclusiveStartKey != nil {
		start := s(in.ExclusiveStartKey["sk"])
		i := slices.Index(sks, start) + 1
		sks = sks[i:]
	}
	out := &dynamodb.QueryOutput{}
	read := sks
	if len(read) > int(*in.Limit) {
		read = read[:*in.Limit]
		out.LastEvaluatedKey = map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: pk}, "sk": &types.AttributeValueMemberS{Value: read[len(read)-1]}}
	}
	for _, sk := range read {
		filtered := aws.ToString(in.FilterExpression) == "#ttl > :now" && in.ExpressionAttributeNames["#ttl"] == "ttl"
		if it := f.rows[pk][sk]; !filtered || n(it["ttl"]) > now {
			out.Items = append(out.Items, it)
		}
	}
	return out, nil
}

func TestPutList(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0).UTC()
	now := t0
	db := &fake{rows: map[string]map[string]map[string]types.AttributeValue{}}
	st := &Store{DB: db, Table: "t", Now: func() time.Time { return now }}
	ctx := context.Background()
	ids := []string{"01A", "01B", "01C", "01D", "01E"}
	for i, id := range ids {
		at := t0.Add(time.Duration(i) * time.Hour)
		if i == 0 {
			at = t0.Add(-Retention) // already expired
		}
		if err := st.Put(ctx, "u1", Record{RollID: id, At: at, Result: json.RawMessage(`{"total":` + strconv.Itoa(i) + `}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Put(ctx, "u2", Record{RollID: "01Z", At: t0, Result: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, "u1", Record{RollID: "01C", At: t0, Result: json.RawMessage(`{}`)}); !errors.Is(err, ErrExists) {
		t.Errorf("a duplicate roll id: %v, want ErrExists", err)
	}

	// Page through newest first, two rows read per page.
	var got []string
	before := ""
	for page := 0; page < 5; page++ {
		recs, next, err := st.List(ctx, "u1", before, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			got = append(got, r.RollID)
		}
		if next == "" {
			break
		}
		before = next
	}
	if want := []string{"01E", "01D", "01C", "01B"}; !slices.Equal(got, want) {
		t.Errorf("rolls %v, want %v (newest first, expired 01A dropped, no u2)", got, want)
	}

	recs, _, _ := st.List(ctx, "u1", "", 1)
	if string(recs[0].Result) != `{"total":4}` || !recs[0].At.Equal(t0.Add(4*time.Hour)) {
		t.Errorf("round trip: %+v", recs[0])
	}
	if ttl := n(db.rows["USER#u1"]["ROLL#01E"]["ttl"]); ttl != t0.Add(4*time.Hour+Retention).Unix() {
		t.Errorf("ttl %d", ttl)
	}

	db.err = errors.New("boom")
	if err := st.Put(ctx, "u1", Record{RollID: "01F", At: t0}); err == nil {
		t.Error("put error swallowed")
	}
	if _, _, err := st.List(ctx, "u1", "", 2); err == nil {
		t.Error("query error swallowed")
	}
}

func TestGet(t *testing.T) {
	db := &fake{rows: map[string]map[string]map[string]types.AttributeValue{}}
	st := &Store{DB: db, Table: "t"}
	ctx := context.Background()
	want := Record{RollID: "01A", At: time.Unix(1_800_000_000, 0).UTC(), Via: "svc", Result: json.RawMessage(`{"total":4}`), Request: "digest"}
	if err := st.Put(ctx, "u1", want); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Get(ctx, "u1", "01A"); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v %v, want %+v", got, err, want)
	}
	if b, _ := json.Marshal(want); strings.Contains(string(b), "digest") {
		t.Errorf("the roll list would show the digest: %s", b)
	}
	// The SDK retrying a write that had landed isn't a repeat; the same roll
	// made a nanosecond later is.
	if err := st.Put(ctx, "u1", want); err != nil {
		t.Errorf("our own row again: %v", err)
	}
	later := want
	later.At = later.At.Add(1)
	if err := st.Put(ctx, "u1", later); !errors.Is(err, ErrExists) {
		t.Errorf("another roll with the id: %v, want ErrExists", err)
	}
	for _, k := range [][2]string{{"u1", "01B"}, {"u2", "01A"}} {
		if _, err := st.Get(ctx, k[0], k[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("%v: %v, want ErrNotFound", k, err)
		}
	}
	db.rows["USER#u1"]["ROLL#01C"] = map[string]types.AttributeValue{"sk": &types.AttributeValueMemberS{Value: "ROLL#01C"}}
	if _, err := st.Get(ctx, "u1", "01C"); err == nil {
		t.Error("a row without doc is not an error")
	}
	db.err = errors.New("boom")
	if _, err := st.Get(ctx, "u1", "01A"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("read error: %v", err)
	}
	if err := st.Put(ctx, "u1", want); err == nil || errors.Is(err, ErrExists) {
		t.Errorf("write error: %v", err)
	}
}
