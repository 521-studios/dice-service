package fairness

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/521-studios/dice-service/service/internal/stats"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type scanDB struct {
	pages [][]map[string]types.AttributeValue
	err   error
	scans int
}

func (f *scanDB) Scan(_ context.Context, in *dynamodb.ScanInput, _ ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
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

type fakeS3 struct {
	keys    []string
	objs    map[string][]byte
	types   map[string]string
	failOn  string // a key whose put fails
	gets    int
	getErr  error
	badBody bool
	hang    bool // block until the ctx ends
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if aws.ToString(in.Key) == f.failOn {
		return nil, errors.New("s3 down")
	}
	b, _ := io.ReadAll(in.Body)
	if f.objs == nil {
		f.objs, f.types = map[string][]byte{}, map[string]string{}
	}
	f.types[aws.ToString(in.Key)] = aws.ToString(in.ContentType)
	f.keys = append(f.keys, aws.ToString(in.Key))
	f.objs[aws.ToString(in.Key)] = b
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.gets++
	switch {
	case f.getErr != nil:
		return nil, f.getErr
	case f.hang:
		<-ctx.Done()
		return nil, ctx.Err()
	case f.badBody:
		return &s3.GetObjectOutput{Body: io.NopCloser(iotest.ErrReader(errors.New("reset")))}, nil
	}
	b, ok := f.objs[aws.ToString(in.Key)]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b))}, nil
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
			dayItem("STATS#d8#csprng", "2026-12-16", 1, 0, 0, 0, 0, 1),           // too few to test
			dayItem("STATS#d6#pixels-521", "2026-12-16", 9, 9, 9, 9, 9, 9),       // a physical die: never reported
			seqItem("SEQ#d6#pixels-api#2026-12-16", "instA#000000", a0),
			dayItem("STATS#d1#csprng", "2026-12-16", 7),                                                                                  // a d1 isn't random
			seqItem("SEQ#d6#quantum#2026-12-15", "instC#000000", a0),                                                                     // another day
			dayItem("STATS#x6#quantum", "2026-12-16", 5),                                                                                 // malformed: skipped
			{"pk": sv("SEQ#d6#quantum#2026-12-16"), "sk": sv("instD#000000"), "b": &types.AttributeValueMemberB{Value: []byte{0, 1, 0}}}, // odd length: skipped
			dayItem("STATS#d6#quantum", "2026-12-14", 100, 100, 100, 100, 100, 100),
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
		t.Fatalf("dice %+v, want d6 quantum and d8 csprng (no d1, no pixels)", snap.Dice)
	}
	q := find(t, snap, "d6", "quantum")
	if q.Day.N != 60 || q.Cumulative.N != 1260 || q.Cumulative.Faces[0] != 210 {
		t.Errorf("counts day %+v cumulative %+v", q.Day, q.Cumulative)
	}
	if ct := q.Cumulative.Tests; ct == nil || ct.ChiSquared.P != 1 || ct.G == nil || ct.G.P != 1 || ct.KS.P != 1 || len(ct.Outside5Sigma) != 0 {
		t.Errorf("perfectly even counts: %+v", ct)
	} else if want := 100 * 5 * math.Sqrt(5.0/1260); math.Abs(ct.FairWithinPct-want) > 1e-9 {
		// 5σ half-width of a d6 face share at n=1260, relative to 1/6: 5·√((1-q)/(qn))
		t.Errorf("fair within %g%%, want %g%%", ct.FairWithinPct, want)
	}
	seq := q.Sequences
	if seq == nil || seq.Streams != 2 || seq.Faces != 502 || seq.Short != 1 || seq.Tests == nil {
		t.Fatalf("sequences %+v", seq)
	}
	if len(seq.Tests.AutocorrP) != MaxLag || seq.Tests.RunsP < 1e-3 {
		t.Errorf("a fair stream's order tests: %+v", seq.Tests)
	}
	if p := find(t, snap, "d8", "csprng"); p.Day.Tests != nil || p.Sequences != nil {
		t.Errorf("tests on 2 dice %+v", p)
	}
	for k, b := range blobs.objs {
		if strings.Contains(k, "pixels") || bytes.Contains(b, []byte("pixels")) {
			t.Errorf("%s has physical dice in it", k)
		}
	}

	// Exports: counts first, latest last, then the snapshot item.
	if blobs.keys[0] != "fairness/export/2026-12-16/counts.csv" || blobs.keys[len(blobs.keys)-1] != "fairness/latest.json" {
		t.Errorf("write order %v", blobs.keys)
	}
	if csv := string(blobs.objs["fairness/export/2026-12-16/counts.csv"]); !strings.Contains(csv, "2026-12-16,d6,quantum,6,10\n") || !strings.Contains(csv, "2026-12-16,d8,csprng,6,1\n") {
		t.Errorf("counts.csv:\n%s", csv)
	}
	if _, ok := blobs.objs["fairness/history/2026-12-16.json"]; !ok {
		t.Error("no history object")
	}
	seqKey := "fairness/export/2026-12-16/sequences/d6-quantum.bin.gz"
	if blobs.types[seqKey] != "application/gzip" || blobs.types["fairness/latest.json"] != "application/json" {
		t.Errorf("content types %v", blobs.types)
	}
	streams := unpack(t, blobs.objs[seqKey])
	if len(streams) != 2 || !slices.Equal(streams[0], append(append([]uint16{}, a0...), a1...)) || !slices.Equal(streams[1], []uint16{3, 4}) {
		t.Errorf("sequence export: %d streams", len(streams))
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
		{Die: "d6", Source: CSPRNG, Cumulative: counts([]int{500, 500, 500, 500, 500, 500}, 6)},
	}}
	got := alarms(s)
	want := []string{"chi_squared", "ks", "runs", "lag 2"} // G never alarms: anti-conservative at small n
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
	ra, qa := stats.Autocorrelation(toInts(a), 1)
	rb, qb := stats.Autocorrelation(toInts(b), 1)
	if want := min(1, 2*min(qa[0], qb[0])); math.Abs(r.Tests.AutocorrP[0]-want) > 1e-12 {
		t.Errorf("autocorrelation p %g, want %g", r.Tests.AutocorrP[0], want)
	}
	if want := (ra[0]*500 + rb[0]*400) / 900; math.Abs(r.Tests.AutocorrR[0]-want) > 1e-12 {
		t.Errorf("r1 %g, want %g", r.Tests.AutocorrR[0], want)
	}
}

func TestDailyJobErrors(t *testing.T) {
	ctx := context.Background()
	if err := (&Job{DB: &scanDB{err: errors.New("throttled")}, S3: &fakeS3{}}).Run(ctx, "2026-12-16"); err == nil {
		t.Error("a failed scan must be an error")
	}
	bad := &scanDB{pages: [][]map[string]types.AttributeValue{{
		{"pk": sv("STATS#d6#quantum"), "sk": sv("DAY#2026-12-16"), "f3": &types.AttributeValueMemberN{Value: "abc"}},
	}}}
	if err := (&Job{DB: bad, S3: &fakeS3{}}).Run(ctx, "2026-12-16"); err == nil {
		t.Error("a corrupt count must be an error")
	}
	blobs := &fakeS3{failOn: "fairness/history/2026-12-16.json"}
	ok := &scanDB{pages: [][]map[string]types.AttributeValue{{dayItem("STATS#d6#quantum", "2026-12-16", 9, 9, 9, 9, 9, 9)}}}
	if err := (&Job{DB: ok, S3: blobs}).Run(ctx, "2026-12-16"); err == nil {
		t.Error("a failed put must be an error")
	}
	if _, wrote := blobs.objs["fairness/latest.json"]; wrote {
		t.Error("latest.json written after the history put failed")
	}
}

// Every stream short: counted, not tested.
func TestSequencesAllShort(t *testing.T) {
	r := sequences(map[string][]uint16{"a": make([]uint16, stats.MinSequence-1)}, 6)
	if r.Streams != 1 || r.Short != 1 || r.Tests != nil {
		t.Errorf("%+v", r)
	}
	full := make([]uint16, stats.MinSequence)
	for i := range full {
		full[i] = uint16(i%6 + 1)
	}
	if r := sequences(map[string][]uint16{"a": full}, 6); r.Short != 0 || r.Tests == nil {
		t.Errorf("a stream of exactly MinSequence must be tested: %+v", r)
	}
}

func TestCountsMinimums(t *testing.T) {
	if c := counts([]int{5, 5, 5, 5, 5, 4}, 6); c.Tests != nil {
		t.Errorf("tests under 5 per face: %+v", c.Tests)
	}
	c := counts([]int{5, 5, 5, 5, 5, 5}, 6)
	if c.Tests == nil || c.Tests.G != nil {
		t.Errorf("at 5 per face: chi-squared yes, G no: %+v", c.Tests)
	}
	if c := counts([]int{20, 20, 20, 20, 20, 19}, 6); c.Tests.G != nil {
		t.Errorf("G under 20 per face: %+v", c.Tests.G)
	}
	c = counts([]int{20, 20, 20, 20, 21, 19}, 6) // exactly 20 per face expected
	if c.Tests == nil || c.Tests.G == nil {
		t.Fatalf("at 20 per face G runs: %+v", c.Tests)
	}
	gs, gp := stats.GTest(c.Faces)
	ks, kp := stats.KS(c.Faces)
	if c.Tests.G.Stat != gs || c.Tests.G.P != gp || c.Tests.KS.Stat != ks || c.Tests.KS.P != kp {
		t.Errorf("G %+v KS %+v", c.Tests.G, c.Tests.KS)
	}
}

// A fair d1000 at the 5-per-face minimum: the normal approximation flagged
// a face in ~2% of snapshots; the exact tail must not.
func TestOutside5SigmaFairD1000(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	flagged := 0
	for range 200 {
		faces := make([]int, 1000)
		for range 5000 {
			faces[rng.IntN(1000)]++
		}
		if len(counts(faces, 1000).Tests.Outside5Sigma) > 0 {
			flagged++
		}
	}
	if flagged > 0 {
		t.Errorf("fair d1000 flagged in %d of 200 snapshots", flagged)
	}
}

func TestBiasedFaceOutside5SigmaExact(t *testing.T) {
	// d1000 at 5 per face: a face seen 25 times (5x expected) is far out.
	faces := make([]int, 1000)
	for i := range faces {
		faces[i] = 5
	}
	// Exact two-sided p (rational sums): 20 is 6.8e-7, inside 5σ's 5.7e-7;
	// 21 is 1.6e-7, outside.
	for count, outside := range map[int]bool{20: false, 21: true, 25: true} {
		for i := range faces {
			faces[i] = 5
		}
		faces[0] = count
		for i := 1; i <= count-5; i++ { // keep n = 5000
			faces[i]--
		}
		c := counts(faces, 1000)
		if c.N != 5000 {
			t.Fatalf("n = %d", c.N)
		}
		got := c.Tests.Outside5Sigma
		if (len(got) > 0 && got[0] == 1) != outside {
			t.Errorf("face 1 seen %d times: outside 5σ = %v", count, got)
		}
	}
}

func TestParseDie(t *testing.T) {
	for _, c := range []struct {
		die, src string
		ok       bool
	}{{"d20", "quantum", true}, {"d1000", "csprng", true}, {"d1001", "csprng", false}, {"d0", "csprng", false}, {"x20", "csprng", false}, {"d20", "", false}, {"d20", "pixels-521", false}, {"d20", "pixels-api", false}, {"d2x", "csprng", false}} {
		if _, ok := parseDie(c.die, c.src); ok != c.ok {
			t.Errorf("parseDie(%q, %q) ok=%v", c.die, c.src, ok)
		}
	}
}

// history.json is rebuilt from every day's counts: a row per day, die and
// source, cumulative up to that day; days after the run's date are left out.
func TestHistorySeries(t *testing.T) {
	db := &scanDB{pages: [][]map[string]types.AttributeValue{{
		dayItem("STATS#d6#quantum", "2026-12-16", 10, 10, 10, 10, 10, 10),
		dayItem("STATS#d6#quantum", "2026-12-13", 1, 1, 1, 1, 1, 1),
		dayItem("STATS#d6#quantum", "2026-12-15", 1, 1, 1, 1, 1, 1),
		dayItem("STATS#d6#quantum", "2026-12-11", 1, 1, 1, 1, 1, 1),
		dayItem("STATS#d6#quantum", "2026-12-12", 1, 1, 1, 1, 1, 1),
		dayItem("STATS#d6#quantum", "2026-12-17", 9, 9, 9, 9, 9, 9),
		dayItem("STATS#d20#csprng", "2026-12-16", 1),
	}}}
	blobs := &fakeS3{}
	if err := (&Job{DB: db, S3: blobs, Bucket: "b"}).Run(context.Background(), "2026-12-16"); err != nil {
		t.Fatal(err)
	}
	var h History
	if err := json.Unmarshal(blobs.objs["fairness/history.json"], &h); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, d := range h.Days {
		got = append(got, fmt.Sprintf("%s %s %s %d %v", d.Date, d.Die, d.Source, d.N, d.ChiSquaredP != nil))
	}
	want := []string{ // cumulative: each day adds to the ones before it
		"2026-12-11 d6 quantum 6 false",
		"2026-12-12 d6 quantum 12 false",
		"2026-12-13 d6 quantum 18 false",
		"2026-12-15 d6 quantum 24 false", // under 5 per face: no tests
		"2026-12-16 d6 quantum 84 true",
		"2026-12-16 d20 csprng 1 false",
	}
	if !slices.Equal(got, want) {
		t.Errorf("history rows\n got %q\nwant %q", got, want)
	}
	if i := slices.Index(blobs.keys, "fairness/history.json"); i < 0 || blobs.keys[len(blobs.keys)-1] != "fairness/latest.json" {
		t.Errorf("write order %v", blobs.keys)
	}
}

func TestReaderCache(t *testing.T) {
	blobs := &fakeS3{objs: map[string][]byte{"fairness/latest.json": []byte(`{"date":"x"}`)}}
	r := NewReader(blobs, "b")
	at := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return at }
	ctx := context.Background()
	for range 3 {
		if b, err := r.Get(ctx, LatestKey); err != nil || string(b) != `{"date":"x"}` {
			t.Fatalf("%s %v", b, err)
		}
	}
	if blobs.gets != 1 {
		t.Errorf("gets %d within the cache window, want 1", blobs.gets)
	}
	at = at.Add(CacheFor)
	_, _ = r.Get(ctx, LatestKey)
	if blobs.gets != 2 {
		t.Errorf("gets %d after the window, want 2", blobs.gets)
	}
	if _, err := r.Get(ctx, HistoryKey); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing object: %v", err)
	}
}

func TestReaderErrors(t *testing.T) {
	ctx := context.Background()
	for name, blobs := range map[string]*fakeS3{
		"s3 error": {getErr: errors.New("throttled")},
		"bad body": {badBody: true},
	} {
		r := NewReader(blobs, "b")
		for range 2 {
			if b, err := r.Get(ctx, LatestKey); err == nil || errors.Is(err, ErrNotFound) || b != nil {
				t.Errorf("%s: %q %v", name, b, err)
			}
		}
		if blobs.gets != 2 {
			t.Errorf("%s: a failure was cached (%d gets)", name, blobs.gets)
		}
	}
	// A request whose ctx ends while another holds the slot gives up.
	r := NewReader(&fakeS3{}, "b")
	held := <-r.cache
	done, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := r.Get(done, LatestKey); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled while waiting: %v", err)
	}
	r.cache <- held
}

// A hung S3 read gives up at the reader's own timeout, even when the
// request's ctx has no deadline.
func TestReaderFetchTimeout(t *testing.T) {
	r := NewReader(&fakeS3{hang: true}, "b")
	if r.timeout != fetchTimeout || fetchTimeout <= 0 || fetchTimeout > 10*time.Second {
		t.Fatalf("default fetch timeout %v", r.timeout)
	}
	r.timeout = 20 * time.Millisecond
	done := make(chan error, 1)
	go func() { _, err := r.Get(context.Background(), LatestKey); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("hung fetch: %v", err)
		}
	case <-time.After(time.Second): // well under fetchTimeout, so r.timeout must be what's used
		t.Fatal("a hung fetch wasn't bounded")
	}
}

type fakePresign struct {
	in      *s3.GetObjectInput
	expires time.Duration
	err     error
}

func (f *fakePresign) PresignGetObject(_ context.Context, in *s3.GetObjectInput, opts ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	f.in = in
	var o s3.PresignOptions
	for _, fn := range opts {
		fn(&o)
	}
	f.expires = o.Expires
	if f.err != nil {
		return nil, f.err
	}
	return &v4.PresignedHTTPRequest{URL: "https://s3.example/signed"}, nil
}

func TestReaderURL(t *testing.T) {
	r := NewReader(&fakeS3{}, "bkt")
	if _, err := r.URL(context.Background(), "export/2026-12-17/counts.csv"); err == nil {
		t.Error("URL without a presigner")
	}
	p := &fakePresign{}
	r.Presign = p
	u, err := r.URL(context.Background(), "export/2026-12-17/counts.csv")
	if err != nil || u != "https://s3.example/signed" || aws.ToString(p.in.Bucket) != "bkt" ||
		aws.ToString(p.in.Key) != "fairness/export/2026-12-17/counts.csv" || p.expires != LinkFor {
		t.Errorf("%q %v: %+v, %v", u, err, p.in, p.expires)
	}
	p.err = errors.New("no credentials")
	if u, err := r.URL(context.Background(), "export/x"); err == nil || u != "" || !errors.Is(err, p.err) {
		t.Errorf("failed sign: %q %v", u, err)
	}
}

// The band is exactly the counts Outside5Sigma doesn't flag, so the page's
// shaded band and its red faces always agree.
func TestBand5Sigma(t *testing.T) {
	for _, c := range []struct{ n, sides int }{{120, 6}, {1415, 20}, {7123, 100}, {5000, 1000}, {60, 2}, {57073, 20}, {31, 6}, {10, 2}, {20, 2}} {
		q := 1 / float64(c.sides)
		b := band5Sigma(c.n, q)
		for k := 0; k <= c.n; k++ {
			if flagged := stats.BinomialExact(k, c.n, q) < p5Sigma; flagged != (k < b[0] || k > b[1]) {
				t.Fatalf("n=%d d%d: k=%d flagged=%v, band %v", c.n, c.sides, k, flagged, b)
			}
		}
	}
	if got := counts([]int{40, 20, 20, 20, 20, 0}, 6).Tests.Band5Sigma; got != band5Sigma(120, 1.0/6) {
		t.Errorf("counts didn't publish the band: %v", got)
	}
}
