package fairness

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/521-studios/dice-service/service/internal/stats"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func TestRecordLuck(t *testing.T) {
	db := &fakeDB{}
	dice := []Die{{6, 4, Quantum, ""}, {6, 4, CSPRNG, ""}, {6, 1, CSPRNG, ""}, {1, 1, CSPRNG, ""}, {6, 6, "", "px1"}}
	if err := New(db, "t", "inst").RecordLuck(context.Background(), "alice", dice); err != nil {
		t.Fatal(err)
	}
	if len(db.updates) != 1 || len(db.puts) != 0 { // no d1, no Pixel, no sequence
		t.Fatalf("%d updates, %d puts", len(db.updates), len(db.puts))
	}
	u := db.updates[0]
	if s(u.Key["pk"]) != "USER#alice" || s(u.Key["sk"]) != "LUCK#d6" || aws.ToString(u.UpdateExpression) != "ADD n :n, f1 :f1, f4 :f4" ||
		s(u.ExpressionAttributeValues[":n"]) != "3" || s(u.ExpressionAttributeValues[":f4"]) != "2" {
		t.Errorf("update %v %s %v", u.Key, aws.ToString(u.UpdateExpression), u.ExpressionAttributeValues)
	}
	if err := New(&fakeDB{err: errors.New("throttled")}, "t", "inst").RecordLuck(context.Background(), "alice", dice); err == nil {
		t.Error("a failed count must be an error")
	}
}

func TestLuck(t *testing.T) {
	item := func(sk string, faces ...int) map[string]types.AttributeValue {
		it := dayItem("USER#alice", "", faces...)
		it["sk"] = sv(sk)
		return it
	}
	db := &fakeDB{pages: []*dynamodb.QueryOutput{
		{Items: []map[string]types.AttributeValue{item("LUCK#d20", 1)}, LastEvaluatedKey: map[string]types.AttributeValue{"pk": sv("x")}},
		{Items: []map[string]types.AttributeValue{item("LUCK#d4", 5, 5, 5, 5), item("LUCK#d6", 0, 0, 10, 10, 10, 30)}},
	}}
	got, err := New(db, "t", "inst").Luck(context.Background(), "alice")
	if err != nil || len(got) != 3 || got[0].Sides != 4 || got[1].Sides != 6 || got[2].Sides != 20 {
		t.Fatalf("%+v %v", got, err)
	}
	if q := db.queries; len(q) != 2 || s(q[0].ExpressionAttributeValues[":pk"]) != "USER#alice" || s(q[0].ExpressionAttributeValues[":luck"]) != "LUCK#d" || q[1].ExclusiveStartKey == nil {
		t.Errorf("queries %+v", q)
	}
	even, lucky, few := got[0], got[1], got[2]
	if even.N != 20 || even.Average != 2.5 || even.Expected != 2.5 || even.LuckierThanPct == nil || math.Abs(*even.LuckierThanPct-50) > 1e-9 || even.Tests == nil {
		t.Errorf("even d4: %+v", even)
	}
	if !slices.Equal(lucky.Faces, []int{0, 0, 10, 10, 10, 30}) || lucky.Average != 5 || lucky.LuckierThanPct == nil || *lucky.LuckierThanPct < 99.99 {
		t.Errorf("lucky d6: %+v", lucky)
	}
	chi, chiP := stats.ChiSquared(lucky.Faces)
	ks, ksP := stats.KS(lucky.Faces)
	if want := (LuckTests{Test{chi, chiP}, Test{ks, ksP}}); lucky.Tests == nil || *lucky.Tests != want {
		t.Errorf("tests %+v, want %+v", lucky.Tests, want)
	}
	if few.N != 1 || few.Average != 1 || few.LuckierThanPct != nil || few.Tests != nil {
		t.Errorf("one d20: %+v", few)
	}

	if l := luck([]int{35, 0, 0, 0, 0, 0}, 6); *l.LuckierThanPct > 1e-6 {
		t.Errorf("all ones: luckier than %g%%", *l.LuckierThanPct)
	}
	// 48 d2s expect 24 twos, sd √12: 27 is z = 0.8660, and Φ(z) = 80.68%.
	if l := luck([]int{21, 27}, 2); math.Abs(*l.LuckierThanPct-80.68) > 0.01 {
		t.Errorf("27 of 48 twos: luckier than %g%%, want 80.68%%", *l.LuckierThanPct)
	}

	if got, err := New(&fakeDB{pages: []*dynamodb.QueryOutput{{}}}, "t", "inst").Luck(context.Background(), "new"); err != nil || got == nil || len(got) != 0 {
		t.Errorf("no rolls: %v %v, want an empty list", got, err)
	}
	for name, db := range map[string]*fakeDB{
		"query fails": {err: errors.New("throttled")},
		"bad key":     {pages: []*dynamodb.QueryOutput{{Items: []map[string]types.AttributeValue{item("LUCK#dx", 1)}}}},
		"bad count":   {pages: []*dynamodb.QueryOutput{{Items: []map[string]types.AttributeValue{{"pk": sv("USER#alice"), "sk": sv("LUCK#d6"), "f1": sv("x")}}}}},
	} {
		if _, err := New(db, "t", "inst").Luck(context.Background(), "alice"); err == nil || strings.Contains(err.Error(), "alice") {
			t.Errorf("%s: %v, want an error that doesn't name the user", name, err)
		}
	}
}
