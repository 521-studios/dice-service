package fairness

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

type fakeDB struct {
	updates []*dynamodb.UpdateItemInput
	puts    []*dynamodb.PutItemInput
	pages   []*dynamodb.QueryOutput // Query's answers, in order
	queries []dynamodb.QueryInput
	err     error
}

func (f *fakeDB) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.queries = append(f.queries, *in)
	if f.err != nil {
		return nil, f.err
	}
	return f.pages[len(f.queries)-1], nil
}

func (f *fakeDB) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.updates = append(f.updates, in)
	return &dynamodb.UpdateItemOutput{}, f.err
}

func (f *fakeDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.puts = append(f.puts, in)
	return &dynamodb.PutItemOutput{}, f.err
}

func s(av types.AttributeValue) string {
	switch v := av.(type) {
	case *types.AttributeValueMemberS:
		return v.Value
	case *types.AttributeValueMemberN:
		return v.Value
	}
	return "?"
}

func newAt(db DB, at *time.Time) *Recorder {
	r := New(db, "t", "inst")
	r.now = func() time.Time { return *at }
	<-r.seq
	r.seq <- &batches{faces: map[string][]uint16{}, flushed: *at}
	return r
}

func TestCounts(t *testing.T) {
	at := time.Date(2026, 12, 17, 23, 0, 0, 0, time.UTC)
	db := &fakeDB{}
	r := newAt(db, &at)
	if err := r.Record(context.Background(), []Die{{20, 17, Quantum, ""}, {20, 17, Quantum, ""}, {20, 3, Quantum, ""}, {6, 2, CSPRNG, ""}, {6, 4, "", "px1"}, {6, 4, "", "px1"}}); err != nil {
		t.Fatal(err)
	}
	got := map[string]*dynamodb.UpdateItemInput{}
	for _, u := range db.updates {
		got[s(u.Key["pk"])+" "+s(u.Key["sk"])] = u
	}
	d20 := got["STATS#d20#quantum DAY#2026-12-17"]
	d6 := got["STATS#d6#csprng DAY#2026-12-17"]
	dev := got["DEVSTATS#px1#d6 DAY#2026-12-17"]
	// The Pixel's faces go only to its own counts: no STATS# item, no sequence.
	if len(db.updates) != 3 || d20 == nil || d6 == nil || dev == nil {
		t.Fatalf("updates: %v", got)
	}
	if aws.ToString(d20.UpdateExpression) != "ADD n :n, f3 :f3, f17 :f17" ||
		s(d20.ExpressionAttributeValues[":n"]) != "3" || s(d20.ExpressionAttributeValues[":f17"]) != "2" || s(d20.ExpressionAttributeValues[":f3"]) != "1" {
		t.Errorf("d20 update: %s %v", aws.ToString(d20.UpdateExpression), d20.ExpressionAttributeValues)
	}
	if aws.ToString(dev.UpdateExpression) != "ADD n :n, f4 :f4" || s(dev.ExpressionAttributeValues[":n"]) != "2" {
		t.Errorf("device update: %s %v", aws.ToString(dev.UpdateExpression), dev.ExpressionAttributeValues)
	}
	if len(db.puts) != 0 {
		t.Errorf("flushed early: %d puts", len(db.puts))
	}
	at = at.Add(2 * time.Minute)
	if err := r.Record(context.Background(), []Die{{6, 4, "", "px1"}}); err != nil {
		t.Fatal(err)
	}
	if len(db.puts) != 2 {
		t.Errorf("%d sequences, want d20 quantum and d6 csprng only", len(db.puts))
	}
}

func TestSequenceFlush(t *testing.T) {
	at := time.Date(2026, 12, 17, 23, 0, 0, 0, time.UTC)
	db := &fakeDB{}
	r := newAt(db, &at)
	ctx := context.Background()
	_ = r.Record(ctx, []Die{{6, 5, Quantum, ""}, {6, 1, Quantum, ""}})
	at = at.Add(30 * time.Second)
	_ = r.Record(ctx, []Die{{6, 6, Quantum, ""}})
	if len(db.puts) != 0 {
		t.Fatalf("flushed within the minute: %d", len(db.puts))
	}
	at = at.Add(31 * time.Second) // 61s since the last flush
	_ = r.Record(ctx, []Die{{6, 2, Quantum, ""}})
	if len(db.puts) != 1 {
		t.Fatalf("puts after a minute: %d", len(db.puts))
	}
	it := db.puts[0].Item
	b := it["b"].(*types.AttributeValueMemberB).Value
	var faces []int
	for i := 0; i < len(b); i += 2 {
		faces = append(faces, int(binary.BigEndian.Uint16(b[i:])))
	}
	if s(it["pk"]) != "SEQ#d6#quantum#2026-12-17" || s(it["sk"]) != "inst#000000" || len(faces) != 4 ||
		faces[0] != 5 || faces[1] != 1 || faces[2] != 6 || faces[3] != 2 {
		t.Errorf("batch %s %s %v", s(it["pk"]), s(it["sk"]), faces)
	}
	if want := strconv.FormatInt(at.Add(SeqRetention).Unix(), 10); s(it["ttl"]) != want {
		t.Errorf("ttl %s, want %s", s(it["ttl"]), want)
	}

	// 4096 faces flush at once, as the instance's next batch.
	many := make([]Die, batchFaces)
	for i := range many {
		many[i] = Die{4, i%4 + 1, CSPRNG, ""}
	}
	_ = r.Record(ctx, many)
	if len(db.puts) != 2 || s(db.puts[1].Item["sk"]) != "inst#000001" {
		t.Errorf("4096 faces: %d puts", len(db.puts))
	}
}

// DynamoDB refuses an expression over 4 KB, which would lose the whole roll.
func TestCountManyFaces(t *testing.T) {
	db, n := &fakeDB{}, 0
	dice := make([]Die, 1000)
	for i := range dice {
		dice[i] = Die{1000, i + 1, CSPRNG, ""}
	}
	if err := New(db, "t", "inst").count(context.Background(), "2026-12-17", dice); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, u := range db.updates {
		if e := aws.ToString(u.UpdateExpression); len(e) > 4096 {
			t.Errorf("a %d-byte expression", len(e))
		}
		c, _ := strconv.Atoi(s(u.ExpressionAttributeValues[":n"]))
		n += c
		for k := range u.ExpressionAttributeValues {
			seen[k] = true
		}
	}
	if n != 1000 || len(seen) != 1001 {
		t.Errorf("counted %d dice and %d faces, want 1000 of each", n, len(seen)-1)
	}
}

func TestCountError(t *testing.T) {
	at := time.Now()
	db := &fakeDB{err: errors.New("throttled")}
	if err := newAt(db, &at).Record(context.Background(), []Die{{6, 1, CSPRNG, ""}}); err == nil {
		t.Error("a failed count must be an error")
	}
}

// A Pixel's days are summed over every page and tested as the daily job does.
func TestDevice(t *testing.T) {
	item := func(faces ...int) map[string]types.AttributeValue {
		it := map[string]types.AttributeValue{}
		for i, n := range faces {
			if n > 0 { // a face never rolled has no attribute
				it["f"+strconv.Itoa(i+1)] = num(n)
			}
		}
		return it
	}
	more := map[string]types.AttributeValue{"pk": num(1)}
	db := &fakeDB{pages: []*dynamodb.QueryOutput{
		{Items: []map[string]types.AttributeValue{item(5, 0, 5, 5), item(0, 1)}, LastEvaluatedKey: more},
		{Items: []map[string]types.AttributeValue{item(0, 4, 0, 1)}},
	}}
	c, err := New(db, "t", "inst").Device(context.Background(), "px#1", 4)
	if err != nil || c.N != 21 || !slices.Equal(c.Faces, []int{5, 5, 5, 6}) || c.Tests == nil {
		t.Errorf("counts: %+v %v", c, err)
	}
	if len(db.queries) != 2 || s(db.queries[0].ExpressionAttributeValues[":pk"]) != "DEVSTATS#px#1#d4" || db.queries[1].ExclusiveStartKey == nil {
		t.Errorf("queries: %+v", db.queries)
	}

	// Never rolled, or too few rolls to test: zeroes, not null.
	c, err = New(&fakeDB{pages: []*dynamodb.QueryOutput{{}}}, "t", "inst").Device(context.Background(), "px", 4)
	if err != nil || c.N != 0 || !slices.Equal(c.Faces, []int{0, 0, 0, 0}) || c.Tests != nil {
		t.Errorf("no rolls: %+v %v", c, err)
	}
	// A d1 can be registered; it has nothing to test.
	c, err = New(&fakeDB{pages: []*dynamodb.QueryOutput{{Items: []map[string]types.AttributeValue{item(50)}}}}, "t", "inst").Device(context.Background(), "px", 1)
	if err != nil || c.N != 50 || c.Tests != nil {
		t.Errorf("d1: %+v %v", c, err)
	}
	bad := map[string]types.AttributeValue{"f1": &types.AttributeValueMemberS{Value: "x"}}
	for name, db := range map[string]*fakeDB{
		"query fails": {err: errors.New("throttled")},
		"bad count":   {pages: []*dynamodb.QueryOutput{{Items: []map[string]types.AttributeValue{bad}}}},
	} {
		if _, err := New(db, "t", "inst").Device(context.Background(), "px", 4); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
