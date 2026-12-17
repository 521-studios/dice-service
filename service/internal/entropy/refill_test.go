package entropy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// refillFake holds the pool as chunk count plus numeric single items. It
// honours only the exact expressions Run uses; anything else fails the test.
type refillFake struct {
	t       *testing.T
	chunks  int
	nums    map[string]map[string]int64 // pk -> attribute -> value
	writes  []string                    // pks of UpdateItems that changed something
	unproc  int                         // BatchWriteItem leaves this many unprocessed, once
	batches int                         // BatchWriteItem fails after this many (0: never)
	upErr   error                       // UpdateItem on the level fails
	qFailAt int                         // this Query call (1-based) fails
	queries int
}

func newRefillFake(t *testing.T, chunks int) *refillFake {
	return &refillFake{t: t, chunks: chunks, nums: map[string]map[string]int64{}}
}

func (f *refillFake) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	f.queries++
	if f.queries == f.qFailAt {
		return nil, errors.New("query down")
	}
	if aws.ToString(in.KeyConditionExpression) != "pk = :pk" || in.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value != ChunkPK || in.Select != types.SelectCount || !aws.ToBool(in.ConsistentRead) {
		f.t.Fatalf("unexpected query %+v", in)
	}
	// Two pages, to prove count follows LastEvaluatedKey.
	if in.ExclusiveStartKey == nil && f.chunks > 1 {
		return &dynamodb.QueryOutput{Count: int32(f.chunks / 2), LastEvaluatedKey: map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: ChunkPK}}}, nil
	}
	n := f.chunks
	if in.ExclusiveStartKey != nil {
		n -= f.chunks / 2
	}
	return &dynamodb.QueryOutput{Count: int32(n)}, nil
}

func (f *refillFake) BatchWriteItem(_ context.Context, in *dynamodb.BatchWriteItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error) {
	if f.batches--; f.batches == 0 {
		return nil, errors.New("throttled")
	}
	reqs := in.RequestItems["t"]
	if len(reqs) > 25 {
		f.t.Fatalf("batch of %d", len(reqs))
	}
	out := &dynamodb.BatchWriteItemOutput{}
	if f.unproc > 0 {
		out.UnprocessedItems = map[string][]types.WriteRequest{"t": reqs[:f.unproc]}
		reqs, f.unproc = reqs[f.unproc:], 0
	}
	for _, r := range reqs {
		it := r.PutRequest.Item
		if it["pk"].(*types.AttributeValueMemberS).Value != ChunkPK || len(it["bytes"].(*types.AttributeValueMemberB).Value) != ChunkSize {
			f.t.Fatalf("bad chunk %+v", it)
		}
		f.chunks++
	}
	return out, nil
}

func (f *refillFake) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	pk := in.Key["pk"].(*types.AttributeValueMemberS).Value
	sk := in.Key["sk"].(*types.AttributeValueMemberS).Value
	if pk == LevelPK && f.upErr != nil {
		return nil, f.upErr
	}
	if (pk == LevelPK) != (sk == LevelSK) || (pk != LevelPK && sk != onlySK) {
		f.t.Fatalf("bad key %s/%s", pk, sk)
	}
	val := func(k string) int64 {
		n, _ := strconv.ParseInt(in.ExpressionAttributeValues[k].(*types.AttributeValueMemberN).Value, 10, 64)
		return n
	}
	item := f.nums[pk]
	if item == nil {
		item = map[string]int64{}
	}
	// "attribute_not_exists(#a) OR #a <op> :v"
	if c := aws.ToString(in.ConditionExpression); c != "" {
		var a, op, v string
		parts := strings.Fields(c)
		if len(parts) != 5 || parts[1] != "OR" || parts[0] != "attribute_not_exists("+parts[2]+")" {
			f.t.Fatalf("unexpected condition %q", c)
		}
		a, op, v = in.ExpressionAttributeNames[parts[2]], parts[3], parts[4]
		have, ok := item[a]
		pass := !ok
		switch op {
		case "<":
			pass = pass || have < val(v)
		case "<>":
			pass = pass || have != val(v)
		default:
			f.t.Fatalf("unexpected op %q", op)
		}
		if !pass {
			return nil, &types.ConditionalCheckFailedException{}
		}
	}
	switch u := aws.ToString(in.UpdateExpression); u {
	case "SET #u = :until":
		item["until"] = val(":until")
	case "SET #l = :n":
		item["level"] = val(":n")
	case "ADD #c :one SET #ttl = :ttl":
		item["calls"] += val(":one")
		item["ttl"] = val(":ttl")
	default:
		f.t.Fatalf("unexpected update %q", u)
	}
	f.nums[pk] = item
	f.writes = append(f.writes, pk)
	return &dynamodb.UpdateItemOutput{}, nil
}

var noon = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func newRefiller(db *refillFake, fetch func(context.Context) ([]byte, error)) (*Refiller, *int) {
	calls := 0
	return &Refiller{DB: db, Table: "t", Cap: 15, Now: func() time.Time { return noon },
		Fetch: func(ctx context.Context) ([]byte, error) {
			calls++
			if fetch != nil {
				return fetch(ctx)
			}
			return make([]byte, Capacity*ChunkSize), nil // what one ANU call returns
		}}, &calls
}

func captureLog(t *testing.T) *bytes.Buffer {
	var b bytes.Buffer
	log.SetOutput(&b)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &b
}

func TestLowPoolRefillsOnce(t *testing.T) {
	db := newRefillFake(t, Low-1)
	r, calls := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if *calls != 1 || db.chunks != Low-1+Capacity {
		t.Fatalf("calls %d, chunks %d", *calls, db.chunks)
	}
	if got := db.nums[LevelPK]["level"]; got != int64(db.chunks) {
		t.Fatalf("level %d, want %d", got, db.chunks)
	}
	if b := db.nums[budgetPK+"2026-12"]; b["calls"] != 1 || b["ttl"] != noon.AddDate(0, 2, 0).Unix() {
		t.Fatalf("budget %v", b)
	}
	if until := db.nums[leasePK]["until"]; until != noon.Add(time.Hour).Unix() {
		t.Fatalf("lease until %d: a spending run holds it an hour", until)
	}
}

func TestNoSpendHoldsLeaseTwoMinutes(t *testing.T) {
	db := newRefillFake(t, Low)
	r, _ := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if until := db.nums[leasePK]["until"]; until != noon.Add(2*time.Minute).Unix() {
		t.Fatalf("lease until %d", until)
	}
}

func TestZeroCapNeverSpends(t *testing.T) {
	db := newRefillFake(t, 0)
	r, calls := newRefiller(db, nil)
	r.Cap = 0 // ANU_MONTHLY_CAP unset or malformed
	if err := r.Run(context.Background(), false); err != nil || *calls != 0 {
		t.Fatalf("err %v, calls %d", err, *calls)
	}
}

func TestFullEnoughPoolOnlyCorrectsLevel(t *testing.T) {
	db := newRefillFake(t, Low)
	db.nums[LevelPK] = map[string]int64{"level": 3} // drifted
	r, calls := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 || db.nums[LevelPK]["level"] != Low {
		t.Fatalf("calls %d, level %d", *calls, db.nums[LevelPK]["level"])
	}
}

func TestCorrectLevelIsNotRewritten(t *testing.T) {
	// A level write is a stream record: rewriting a low level that is
	// already right would trigger the refill again, forever.
	db := newRefillFake(t, Low)
	db.nums[LevelPK] = map[string]int64{"level": Low}
	r, _ := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	for _, pk := range db.writes {
		if pk == LevelPK {
			t.Fatal("rewrote an unchanged level")
		}
	}
}

func TestBudgetStopsTheCall(t *testing.T) {
	db := newRefillFake(t, 0)
	db.nums[budgetPK+"2026-12"] = map[string]int64{"calls": 15, "ttl": 1}
	r, calls := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 || db.chunks != 0 || db.nums[budgetPK+"2026-12"]["calls"] != 15 {
		t.Fatalf("calls %d, chunks %d, budget %d", *calls, db.chunks, db.nums[budgetPK+"2026-12"]["calls"])
	}
	// Last month's count doesn't carry over.
	db.nums[leasePK] = nil
	r.Now = func() time.Time { return noon.AddDate(0, 1, 0) }
	if err := r.Run(context.Background(), false); err != nil || *calls != 1 {
		t.Fatalf("new month: err %v, calls %d", err, *calls)
	}
}

func TestLeaseHeldDoesNothing(t *testing.T) {
	db := newRefillFake(t, 0)
	db.nums[leasePK] = map[string]int64{"until": noon.Add(time.Minute).Unix()}
	r, calls := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if *calls != 0 || db.queries != 0 {
		t.Fatalf("calls %d, queries %d", *calls, db.queries)
	}
	// An expired lease is taken.
	db.nums[leasePK]["until"] = noon.Add(-time.Second).Unix()
	if err := r.Run(context.Background(), false); err != nil || *calls != 1 {
		t.Fatalf("expired lease: err %v, calls %d", err, *calls)
	}
}

func TestFetchFailureBacksOffAnHour(t *testing.T) {
	db := newRefillFake(t, 0)
	db.nums[LevelPK] = map[string]int64{"level": 5} // drifted
	r, calls := newRefiller(db, func(context.Context) ([]byte, error) { return nil, errors.New("down") })
	if err := r.Run(context.Background(), false); err == nil {
		t.Fatal("want error")
	}
	if until := db.nums[leasePK]["until"]; until != noon.Add(time.Hour).Unix() {
		t.Fatalf("lease until %d", until)
	}
	if db.nums[budgetPK+"2026-12"]["calls"] != 1 {
		t.Fatal("a failed call still counts against the budget")
	}
	if db.nums[LevelPK]["level"] != 0 {
		t.Fatal("a failed refill still corrects the level")
	}
	// The next trigger within the hour does nothing.
	r.Now = func() time.Time { return noon.Add(30 * time.Minute) }
	r.Run(context.Background(), false)
	if *calls != 1 {
		t.Fatalf("calls %d", *calls)
	}
}

func TestUnprocessedChunksAreRetried(t *testing.T) {
	db := newRefillFake(t, 0)
	db.unproc = 3
	r, _ := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if db.chunks != Capacity {
		t.Fatalf("chunks %d", db.chunks)
	}
}

func TestDailyReportsEmpty(t *testing.T) {
	out := captureLog(t)
	db := newRefillFake(t, 0)
	db.nums[budgetPK+"2026-12"] = map[string]int64{"calls": 15, "ttl": 1}
	r, _ := newRefiller(db, nil)
	r.Run(context.Background(), false)
	if strings.Contains(out.String(), EmptyMarker) {
		t.Fatal("stream run reported empty")
	}
	db.nums[leasePK] = nil
	r.Run(context.Background(), true)
	if !strings.Contains(out.String(), EmptyMarker) {
		t.Fatalf("daily run didn't report empty: %s", out)
	}
	// A low pool that isn't empty is not an alarm.
	out.Reset()
	db.nums[leasePK], db.chunks = nil, 1
	r.Run(context.Background(), true)
	if strings.Contains(out.String(), EmptyMarker) {
		t.Fatal("reported a non-empty pool as empty")
	}
}

func TestNoFetchConfigured(t *testing.T) {
	db := newRefillFake(t, 0)
	r, _ := newRefiller(db, nil)
	r.Fetch = nil
	if err := r.Run(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if _, spent := db.nums[budgetPK+"2026-12"]; spent {
		t.Fatal("spent budget with no ANU configured")
	}
}

func TestANUFetch(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "k" || r.URL.RawQuery != "length=1024&type=hex16&size=10" {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"message":"Forbidden"}`))
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()
	a := ANU{URL: srv.URL, Client: srv.Client(), Key: func(context.Context) (string, error) { return "k", nil }}

	body = `{"success":true,"type":"hex16","length":"2","data":["00ff1234","abcd"]}`
	b, err := a.Fetch(context.Background())
	if err != nil || !bytes.Equal(b, []byte{0, 0xff, 0x12, 0x34, 0xab, 0xcd}) {
		t.Fatalf("got %x, %v", b, err)
	}
	for _, bad := range []string{
		`{"success":false,"message":"limit"}`,
		`{"success":true,"data":["zz"]}`,
		`{"success":true,"data":[1,2]}`,
		`not json`,
	} {
		body = bad
		if _, err := a.Fetch(context.Background()); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
	a.Key = func(context.Context) (string, error) { return "wrong", nil }
	if _, err := a.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("forbidden: %v", err)
	}
}

func TestLowMatchesTheStreamFilter(t *testing.T) {
	tf, err := os.ReadFile("../../../terraform/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("range(-1, %d)", Low); !strings.Contains(string(tf), want) {
		t.Fatalf("terraform's stream filter must list levels below Low: want %s", want)
	}
}

func TestPartialRefillReportsTheError(t *testing.T) {
	db := newRefillFake(t, 0)
	db.batches = 2 // the second batch fails
	r, _ := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err == nil || !strings.Contains(err.Error(), "throttled") {
		t.Fatalf("err %v", err)
	}
	if db.chunks != 25 || db.nums[LevelPK]["level"] != 25 {
		t.Fatalf("chunks %d, level %d", db.chunks, db.nums[LevelPK]["level"])
	}
}

func TestLevelWriteErrorIsReturned(t *testing.T) {
	db := newRefillFake(t, Low)
	db.upErr = errors.New("level down")
	r, _ := newRefiller(db, nil)
	if err := r.Run(context.Background(), false); err == nil {
		t.Fatal("want error")
	}
}

func TestRecountFailureKeepsTheRefillError(t *testing.T) {
	db := newRefillFake(t, 0)
	db.batches, db.qFailAt = 2, 2 // the second batch fails, then the recount
	r, _ := newRefiller(db, nil)
	err := r.Run(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "throttled") || !strings.Contains(err.Error(), "query down") {
		t.Fatalf("err %v", err)
	}
}

func TestANUFetchFullSize(t *testing.T) {
	data := make([]string, 1024)
	for i := range data {
		data[i] = strings.Repeat("a1b2", 10) // hex16 x 10 blocks = 20 bytes
	}
	body, _ := json.Marshal(map[string]any{"success": true, "type": "hex16", "length": "1024", "size": "10", "data": data})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(body) }))
	defer srv.Close()
	a := ANU{URL: srv.URL, Client: srv.Client(), Key: func(context.Context) (string, error) { return "k", nil }}
	b, err := a.Fetch(context.Background())
	if err != nil || len(b) != Capacity*ChunkSize {
		t.Fatalf("got %d bytes, %v", len(b), err)
	}
}
