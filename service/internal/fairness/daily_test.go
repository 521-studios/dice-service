package fairness

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/521studios/dice-service/internal/stats"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type scanDB struct {
	pages [][]map[string]types.AttributeValue
	puts  []*dynamodb.PutItemInput
	scans int
}

func (f *scanDB) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	i := f.scans
	f.scans++
	out := &dynamodb.ScanOutput{Items: f.pages[i]}
	if i+1 < len(f.pages) {
		out.LastEvaluatedKey = map[string]types.AttributeValue{"pk": sv(fmt.Sprint(i))}
	}
	if i > 0 && in.ExclusiveStartKey == nil {
		return nil, fmt.Errorf("page %d without a start key", i)
	}
	return out, nil
}

func (f *scanDB) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	f.puts = append(f.puts, in)
	return &dynamodb.PutItemOutput{}, nil
}

type fakeS3 struct {
	keys []string
	objs map[string][]byte
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	if f.objs == nil {
		f.objs = map[string][]byte{}
	}
	f.keys = append(f.keys, aws.ToString(in.Key))
	f.objs[aws.ToString(in.Key)] = b
	return &s3.PutObjectOutput{}, nil
}

func sv(s string) types.AttributeValue { return &types.AttributeValueMemberS{Value: s} }

func dayItem(pk, date string, faces ...int) map[string]types.AttributeValue {
	it := map[string]types.AttributeValue{"pk": sv(pk), "sk": sv("DAY#" + date)}
	for i, c := range faces {
		if c > 0 {
			it[fmt.Sprintf("f%d", i+1)] = num(c)
		}
	}
	return it
}

func seqItem(pk, sk string, faces []uint16) map[string]types.AttributeValue {
	b := make([]byte, 2*len(faces))
	for i, f := range faces {
		binary.BigEndian.PutUint16(b[2*i:], f)
	}
	return map[string]types.AttributeValue{"pk": sv(pk), "sk": sv(sk), "b": &types.AttributeValueMemberB{Value: b}}
}

func fair(rng *rand.Rand, sides, n int) []uint16 {
	out := make([]uint16, n)
	for i := range out {
		out[i] = uint16(rng.IntN(sides) + 1)
	}
	return out
}

func find(t *testing.T, s Snapshot, die, source string) DieResult {
	t.Helper()
	for _, d := range s.Dice {
		if d.Die == die && d.Source == source {
			return d
		}
	}
	t.Fatalf("no %s %s in %+v", die, source, s.Dice)
	return DieResult{}
}

func TestDailyJob(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	a0, a1 := fair(rng, 6, 300), fair(rng, 6, 200)
	db := &scanDB{pages: [][]map[string]types.AttributeValue{
		{
			dayItem("STATS#d6#quantum", "2026-12-15", 100, 100, 100, 100, 100, 100),
			dayItem("STATS#d6#quantum", "2026-12-16", 10, 10, 10, 10, 10, 10),
			dayItem("STATS#d6#quantum", "2026-12-17", 999, 0, 0, 0, 0, 0), // after the date: ignored
			seqItem("SEQ#d6#quantum#2026-12-16", "instA#000001", a1),      // out of order on purpose
		},
		{
			seqItem("SEQ#d6#quantum#2026-12-16", "instA#000000", a0),
			seqItem("SEQ#d6#quantum#2026-12-16", "instB#000000", []uint16{3, 4}), // too short to test
			dayItem("STATS#d6#pixels-521", "2026-12-16", 1, 0, 0, 0, 0, 1),       // too few to test
			dayItem("STATS#d1#csprng", "2026-12-16", 7),                          // a d1 isn't random
		},
	}}
	blobs := &fakeS3{}
	j := &Job{DB: db, Table: "t", S3: blobs, Bucket: "b"}
	if err := j.Run(context.Background(), "2026-12-16"); err != nil {
		t.Fatal(err)
	}
	if db.scans != 2 {
		t.Errorf("scans %d, want 2 pages", db.scans)
	}

	var snap Snapshot
	if err := json.Unmarshal(blobs.objs["fairness/latest.json"], &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Dice) != 2 {
		t.Fatalf("dice %+v, want d6 quantum and d6 pixels-521 (no d1)", snap.Dice)
	}
	q := find(t, snap, "d6", "quantum")
	if q.Day.N != 60 || q.Cumulative.N != 660 || q.Cumulative.Faces[0] != 110 {
		t.Errorf("counts day %+v cumulative %+v", q.Day, q.Cumulative)
	}
	if ct := q.Cumulative.Tests; ct == nil || ct.ChiSquared.P != 1 || ct.G.P != 1 || len(ct.Outside5Sigma) != 0 {
		t.Errorf("perfectly even counts: %+v", ct)
	} else if want := 100 * 5 * math.Sqrt(5.0/660); math.Abs(ct.FairWithinPct-want) > 1e-9 {
		// 5σ half-width of a d6 face share at n=660, relative to 1/6: 5·√((1-q)/(qn))
		t.Errorf("fair within %g%%, want %g%%", ct.FairWithinPct, want)
	}
	seq := q.Sequences
	if seq == nil || seq.Streams != 2 || seq.Faces != 502 || seq.Short != 1 || seq.Tests == nil {
		t.Fatalf("sequences %+v", seq)
	}
	if len(seq.Tests.AutocorrP) != MaxLag || seq.Tests.RunsP < 1e-3 {
		t.Errorf("a fair stream's order tests: %+v", seq.Tests)
	}
	if p := find(t, snap, "d6", "pixels-521"); p.Day.Tests != nil || p.Sequences != nil {
		t.Errorf("pixels: tests on 2 dice %+v", p)
	}

	// Exports: counts first, latest last, then the snapshot item.
	if blobs.keys[0] != "fairness/export/2026-12-16/counts.csv" || blobs.keys[len(blobs.keys)-1] != "fairness/latest.json" {
		t.Errorf("write order %v", blobs.keys)
	}
	if csv := string(blobs.objs["fairness/export/2026-12-16/counts.csv"]); !strings.Contains(csv, "2026-12-16,d6,quantum,1,10\n") {
		t.Errorf("counts.csv:\n%s", csv)
	}
	if _, ok := blobs.objs["fairness/history/2026-12-16.json"]; !ok {
		t.Error("no history object")
	}
	streams := unpack(t, blobs.objs["fairness/export/2026-12-16/sequences/d6-quantum.bin.gz"])
	if len(streams) != 2 || !slices.Equal(streams[0], append(append([]uint16{}, a0...), a1...)) || !slices.Equal(streams[1], []uint16{3, 4}) {
		t.Errorf("sequence export: %d streams", len(streams))
	}
	if len(db.puts) != 1 || str(db.puts[0].Item["pk"]) != "FAIRNESS" || str(db.puts[0].Item["sk"]) != "SNAP#2026-12-16" {
		t.Errorf("snapshot item %+v", db.puts)
	}
}

func TestDailyJobBadDate(t *testing.T) {
	if err := (&Job{}).Run(context.Background(), "yesterday"); err == nil {
		t.Error("a bad date must be an error")
	}
}

func TestAlarms(t *testing.T) {
	biased := counts([]int{1000, 500, 500, 500, 500, 500}, 6)
	stuck := &SeqResult{Tests: &SeqTests{RunsP: 1e-9, AutocorrP: []float64{1, 1e-7}}}
	s := Snapshot{Date: "2026-12-16", Dice: []DieResult{
		{Die: "d6", Source: Quantum, Cumulative: biased, Sequences: stuck},
		{Die: "d6", Source: Pixels521, Cumulative: biased, Sequences: stuck}, // a real die may be biased
		{Die: "d6", Source: CSPRNG, Cumulative: counts([]int{500, 500, 500, 500, 500, 500}, 6)},
	}}
	got := alarms(s)
	want := []string{"chi_squared", "g", "ks", "runs", "lag 2"}
	if len(got) != len(want) {
		t.Fatalf("alarms %q", got)
	}
	for _, w := range want {
		hit := false
		for _, g := range got {
			hit = hit || (strings.HasPrefix(g, "d6 quantum") && strings.Contains(g, w))
		}
		if !hit {
			t.Errorf("no %s alarm in %q", w, got)
		}
	}
}

func TestBiasedFaceOutside5Sigma(t *testing.T) {
	c := counts([]int{1200, 1000, 1000, 1000, 1000, 800}, 6)
	if c.Tests == nil || len(c.Tests.Outside5Sigma) != 2 || c.Tests.Outside5Sigma[0] != 1 || c.Tests.Outside5Sigma[1] != 6 {
		t.Errorf("outside 5σ: %+v", c.Tests)
	}
}

func unpack(t *testing.T, gz []byte) [][]uint16 {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	var out [][]uint16
	for {
		var n uint32
		if err := binary.Read(zr, binary.BigEndian, &n); err == io.EOF {
			return out
		} else if err != nil {
			t.Fatal(err)
		}
		s := make([]uint16, n)
		if err := binary.Read(zr, binary.BigEndian, s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
}

// The order p-values are the smallest stream's, times the number tested.
func TestSequenceBonferroni(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	a, b := fair(rng, 6, 500), fair(rng, 6, 400)
	r := sequences(map[string][]uint16{"a": a, "b": b, "c": {1, 2}}, 6)
	toInts := func(s []uint16) []int {
		out := make([]int, len(s))
		for i, f := range s {
			out[i] = int(f)
		}
		return out
	}
	_, pa := stats.Runs(toInts(a), 6)
	_, pb := stats.Runs(toInts(b), 6)
	if want := min(1, 2*min(pa, pb)); math.Abs(r.Tests.RunsP-want) > 1e-12 {
		t.Errorf("runs p %g, want %g", r.Tests.RunsP, want)
	}
	ra, _ := stats.Autocorrelation(toInts(a), 1)
	rb, _ := stats.Autocorrelation(toInts(b), 1)
	if want := (ra[0]*500 + rb[0]*400) / 900; math.Abs(r.Tests.AutocorrR[0]-want) > 1e-12 {
		t.Errorf("r1 %g, want %g", r.Tests.AutocorrR[0], want)
	}
}
