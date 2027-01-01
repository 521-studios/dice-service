package fairness

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/521-studios/dice-service/service/internal/stats"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// AlarmP is the cumulative p-value below which the daily job raises the
// FAIRNESS_ALARM.
const AlarmP = 1e-6

// MaxLag is the longest autocorrelation lag the daily job tests.
const MaxLag = 20

// JobDB is the DynamoDB call the daily job makes.
type JobDB interface {
	Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
}

// Blobs is the S3 call the daily job makes.
type Blobs interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// Job is the daily fairness run: it tests one day's dice and everything up
// to that day, then writes the snapshot and the raw exports to S3.
type Job struct {
	DB     JobDB
	Table  string
	S3     Blobs
	Bucket string
}

// Snapshot is one day's results: the public JSON at fairness/latest.json and
// fairness/history/<date>.json.
type Snapshot struct {
	Date string      `json:"date"`
	Dice []DieResult `json:"dice"`
}

// DieResult is one die size and source. Sources are never pooled.
type DieResult struct {
	Die        string     `json:"die"` // "d20"
	Sides      int        `json:"sides"`
	Source     string     `json:"source"`
	Day        Counts     `json:"day"`
	Cumulative Counts     `json:"cumulative"`
	Sequences  *SeqResult `json:"sequences,omitempty"` // the day's, when a stream was long enough
}

// Counts is a face distribution and, once there's enough of it (5 expected
// per face), the goodness-of-fit tests on it.
type Counts struct {
	N     int         `json:"n"`
	Faces []int       `json:"faces"` // Faces[i] is face i+1
	Tests *CountTests `json:"tests,omitempty"`
}

// CountTests are the tests on a face distribution. G is reported only from
// 20 expected per face: below that its χ² approximation runs small on a fair
// die. FairWithinPct is the 5σ precision reached (±x% of 1/sides);
// Outside5Sigma lists the faces whose exact binomial p is past 5σ's.
type CountTests struct {
	ChiSquared    Test    `json:"chi_squared"`
	G             *Test   `json:"g,omitempty"`
	KS            Test    `json:"ks"`
	FairWithinPct float64 `json:"fair_within_pct"`
	Outside5Sigma []int   `json:"outside_5sigma,omitempty"`
	Band5Sigma    [2]int  `json:"band_5sigma"` // the counts a face may have, inclusive, and not be in Outside5Sigma
}

// p5Sigma is the two-sided p-value of a 5σ normal deviation.
var p5Sigma = math.Erfc(5 / math.Sqrt2)

// Test is a statistic and its p-value.
type Test struct {
	Stat float64 `json:"stat"`
	P    float64 `json:"p"`
}

// SeqResult is the day's ordered faces per instance stream (order is exact
// only within one), and the order tests once a stream is long enough.
type SeqResult struct {
	Streams int       `json:"streams"`
	Faces   int       `json:"faces"`
	Short   int       `json:"short_streams"` // under stats.MinSequence, not tested
	Tests   *SeqTests `json:"tests,omitempty"`
	streams [][]uint16
}

// SeqTests are the runs and autocorrelation tests over the long streams.
// P-values are the smallest over the streams, Bonferroni-adjusted for their
// number, so they compare with a single test's.
type SeqTests struct {
	RunsP     float64   `json:"runs_p"`
	AutocorrR []float64 `json:"autocorrelation_r"` // lags 1..MaxLag, weighted by stream length
	AutocorrP []float64 `json:"autocorrelation_p"`
}

type dieKey struct {
	sides  int
	source string
}

// Run tests date (yyyy-mm-dd) and writes the results. It's idempotent: a
// rerun overwrites the same objects.
func (j *Job) Run(ctx context.Context, date string) error {
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return fmt.Errorf("fairness: date %q: %w", date, err)
	}
	day, cum, seqs, days, err := j.load(ctx, date)
	if err != nil {
		return err
	}
	snap := build(date, day, cum, seqs)
	for _, a := range alarms(snap) {
		log.Printf("FAIRNESS_ALARM %s", a)
	}
	return j.write(ctx, snap, series(days))
}

// load scans the table for every STATS# day item up to date and date's SEQ#
// batches. ponytail: a full-table scan (filtered server-side) once a day;
// add a die/source index item if the table grows past a few million items.
func (j *Job) load(ctx context.Context, date string) (day, cum map[dieKey][]int, seqs map[dieKey]map[string][]uint16, days map[string]map[dieKey][]int, err error) {
	day, cum, seqs, days = map[dieKey][]int{}, map[dieKey][]int{}, map[dieKey]map[string][]uint16{}, map[string]map[dieKey][]int{}
	batches := map[dieKey]map[string]map[string][]uint16{} // die → instance → batch sk → faces
	in := &dynamodb.ScanInput{
		TableName:        aws.String(j.Table),
		FilterExpression: aws.String("begins_with(pk, :st) OR (begins_with(pk, :sq) AND contains(pk, :day))"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":st":  &types.AttributeValueMemberS{Value: "STATS#"},
			":sq":  &types.AttributeValueMemberS{Value: "SEQ#"},
			":day": &types.AttributeValueMemberS{Value: "#" + date},
		},
	}
	for {
		out, err := j.DB.Scan(ctx, in)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("fairness: scan: %w", err)
		}
		for _, it := range out.Items {
			pk, sk := str(it["pk"]), str(it["sk"])
			parts := strings.Split(pk, "#")
			switch {
			case parts[0] == "STATS" && len(parts) == 3 && strings.HasPrefix(sk, "DAY#"):
				d := strings.TrimPrefix(sk, "DAY#")
				k, ok := parseDie(parts[1], parts[2])
				if !ok {
					log.Printf("fairness: skipping %s/%s: bad die or source", pk, sk)
					continue
				}
				if d > date {
					continue
				}
				faces, err := dayFaces(it, k.sides)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				cum[k] = add(cum[k], faces)
				if days[d] == nil {
					days[d] = map[dieKey][]int{}
				}
				days[d][k] = add(days[d][k], faces)
				if d == date {
					day[k] = add(day[k], faces)
				}
			case parts[0] == "SEQ" && len(parts) == 4 && parts[3] == date:
				k, ok := parseDie(parts[1], parts[2])
				b, isB := it["b"].(*types.AttributeValueMemberB)
				inst, _, cut := strings.Cut(sk, "#")
				if !ok || !isB || !cut || len(b.Value)%2 != 0 {
					log.Printf("fairness: skipping %s/%s: bad key or batch", pk, sk)
					continue
				}
				if batches[k] == nil {
					batches[k] = map[string]map[string][]uint16{}
				}
				if batches[k][inst] == nil {
					batches[k][inst] = map[string][]uint16{}
				}
				faces := make([]uint16, len(b.Value)/2)
				for i := range faces {
					faces[i] = binary.BigEndian.Uint16(b.Value[2*i:])
				}
				batches[k][inst][sk] = faces
			}
		}
		if len(out.LastEvaluatedKey) == 0 {
			break
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
	// A stream is an instance's batches in order (sk is <instance>#<%06d n>).
	for k, insts := range batches {
		seqs[k] = map[string][]uint16{}
		for inst, bs := range insts {
			sks := make([]string, 0, len(bs))
			for sk := range bs {
				sks = append(sks, sk)
			}
			sort.Strings(sks)
			var stream []uint16
			for _, sk := range sks {
				stream = append(stream, bs[sk]...)
			}
			seqs[k][inst] = stream
		}
	}
	return day, cum, seqs, days, nil
}

// build runs the tests. A d1 isn't random, so it's skipped.
func build(date string, day, cum map[dieKey][]int, seqs map[dieKey]map[string][]uint16) Snapshot {
	keys := map[dieKey]bool{}
	for k := range cum {
		keys[k] = true
	}
	for k := range seqs {
		keys[k] = true
	}
	snap := Snapshot{Date: date, Dice: []DieResult{}}
	for _, k := range sortedDice(keys) {
		snap.Dice = append(snap.Dice, DieResult{
			Die:        fmt.Sprintf("d%d", k.sides),
			Sides:      k.sides,
			Source:     k.source,
			Day:        counts(day[k], k.sides),
			Cumulative: counts(cum[k], k.sides),
			Sequences:  sequences(seqs[k], k.sides),
		})
	}
	return snap
}

// sortedDice is m's dice by size then source, without d1 (not random).
func sortedDice[V any](m map[dieKey]V) []dieKey {
	var out []dieKey
	for k := range m {
		if k.sides >= 2 {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].sides != out[b].sides {
			return out[a].sides < out[b].sides
		}
		return out[a].source < out[b].source
	})
	return out
}

func counts(faces []int, sides int) Counts {
	if faces == nil {
		faces = make([]int, sides)
	}
	c := Counts{Faces: faces}
	for _, f := range faces {
		c.N += f
	}
	if sides < 2 || c.N < 5*sides { // a d1 isn't random; chi-squared needs ~5 expected per face
		return c
	}
	t := &CountTests{}
	t.ChiSquared.Stat, t.ChiSquared.P = stats.ChiSquared(faces)
	if c.N >= 20*sides {
		t.G = &Test{}
		t.G.Stat, t.G.P = stats.GTest(faces)
	}
	t.KS.Stat, t.KS.P = stats.KS(faces)
	q := 1 / float64(sides)
	t.FairWithinPct = 100 * 5 * math.Sqrt(q*(1-q)/float64(c.N)) / q
	for i, f := range faces {
		if stats.BinomialExact(f, c.N, q) < p5Sigma {
			t.Outside5Sigma = append(t.Outside5Sigma, i+1)
		}
	}
	t.Band5Sigma = band5Sigma(c.N, q)
	c.Tests = t
	return c
}

// band5Sigma is the range of counts the exact test doesn't flag: its p
// falls monotonically away from the mean on each side, so binary search
// finds both edges.
func band5Sigma(n int, q float64) [2]int {
	below := int(math.Floor(float64(n) * q))
	above := int(math.Ceil(float64(n) * q))
	lo := sort.Search(below+1, func(k int) bool { return stats.BinomialExact(k, n, q) >= p5Sigma })
	hi := above + sort.Search(n-above+1, func(i int) bool { return stats.BinomialExact(above+i, n, q) < p5Sigma }) - 1
	return [2]int{lo, hi}
}

func sequences(insts map[string][]uint16, sides int) *SeqResult {
	if len(insts) == 0 {
		return nil
	}
	names := make([]string, 0, len(insts))
	for n := range insts {
		names = append(names, n)
	}
	sort.Strings(names)
	r := &SeqResult{}
	t := &SeqTests{RunsP: 1, AutocorrR: make([]float64, MaxLag), AutocorrP: make([]float64, MaxLag)}
	for l := range t.AutocorrP {
		t.AutocorrP[l] = 1
	}
	tested, testedFaces := 0, 0
	for _, n := range names {
		stream := insts[n]
		r.Streams++
		r.Faces += len(stream)
		r.streams = append(r.streams, stream)
		if len(stream) < stats.MinSequence {
			r.Short++
			continue
		}
		faces := make([]int, len(stream))
		for i, f := range stream {
			faces[i] = int(f)
		}
		tested++
		testedFaces += len(faces)
		_, p := stats.Runs(faces, sides)
		t.RunsP = min(t.RunsP, p)
		ar, ap := stats.Autocorrelation(faces, MaxLag)
		for l := range MaxLag {
			t.AutocorrR[l] += ar[l] * float64(len(faces))
			t.AutocorrP[l] = min(t.AutocorrP[l], ap[l])
		}
	}
	if tested == 0 {
		return r
	}
	bonf := float64(tested)
	t.RunsP = min(1, t.RunsP*bonf)
	for l := range MaxLag {
		t.AutocorrR[l] /= float64(testedFaces)
		t.AutocorrP[l] = min(1, t.AutocorrP[l]*bonf)
	}
	r.Tests = t
	return r
}

// alarms lists every RNG test below AlarmP: cumulative counts, and the day's
// (adjusted) order tests.
func alarms(s Snapshot) []string {
	var out []string
	for _, d := range s.Dice {
		name := d.Die + " " + d.Source
		if t := d.Cumulative.Tests; t != nil {
			for test, p := range map[string]float64{"chi_squared": t.ChiSquared.P, "ks": t.KS.P} {
				if p < AlarmP {
					out = append(out, fmt.Sprintf("%s cumulative %s p=%g", name, test, p))
				}
			}
		}
		if d.Sequences != nil && d.Sequences.Tests != nil {
			q := d.Sequences.Tests
			if q.RunsP < AlarmP {
				out = append(out, fmt.Sprintf("%s %s runs p=%g", name, s.Date, q.RunsP))
			}
			for l, p := range q.AutocorrP {
				if p < AlarmP {
					out = append(out, fmt.Sprintf("%s %s autocorrelation lag %d p=%g", name, s.Date, l+1, p))
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// write puts the exports and history first and latest.json last, so latest
// never points at a day whose exports are missing. S3 is the only record:
// the public API (part 3) reads it.
func (j *Job) write(ctx context.Context, s Snapshot, h History) error {
	snapJSON, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("fairness: snapshot: %w", err)
	}
	var csv strings.Builder
	csv.WriteString("date,die,source,face,count\n")
	for _, d := range s.Dice {
		for i, c := range d.Day.Faces {
			fmt.Fprintf(&csv, "%s,%s,%s,%d,%d\n", s.Date, d.Die, d.Source, i+1, c)
		}
	}
	prefix := "fairness/export/" + s.Date + "/"
	if err := j.put(ctx, prefix+"counts.csv", "text/csv", []byte(csv.String())); err != nil {
		return err
	}
	for _, d := range s.Dice {
		if d.Sequences == nil {
			continue
		}
		gz, err := packStreams(d.Sequences.streams)
		if err != nil {
			return fmt.Errorf("fairness: pack %s %s: %w", d.Die, d.Source, err)
		}
		if err := j.put(ctx, prefix+"sequences/"+d.Die+"-"+d.Source+".bin.gz", "application/gzip", gz); err != nil {
			return err
		}
	}
	if err := j.put(ctx, "fairness/history/"+s.Date+".json", "application/json", snapJSON); err != nil {
		return err
	}
	seriesJSON, err := json.Marshal(h)
	if err != nil {
		return fmt.Errorf("fairness: %s: %w", HistoryKey, err)
	}
	if err := j.put(ctx, "fairness/"+HistoryKey, "application/json", seriesJSON); err != nil {
		return err
	}
	return j.put(ctx, "fairness/"+LatestKey, "application/json", snapJSON)
}

// series is fairness/history.json, rebuilt from every day's counts on each
// run (so a rerun or a late batch corrects it, and the job never reads S3):
// one row per day, die and source with the cumulative count tests up to it.
func series(days map[string]map[dieKey][]int) History {
	dates := make([]string, 0, len(days))
	for d := range days {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	cum := map[dieKey][]int{}
	h := History{Days: []HistoryDay{}}
	for _, date := range dates {
		for k, faces := range days[date] {
			cum[k] = add(cum[k], faces)
		}
		for _, k := range sortedDice(cum) {
			c := counts(cum[k], k.sides)
			row := HistoryDay{Date: date, Die: fmt.Sprintf("d%d", k.sides), Source: k.source, N: c.N}
			if t := c.Tests; t != nil {
				row.ChiSquaredP, row.KSP, row.FairWithinPct = &t.ChiSquared.P, &t.KS.P, &t.FairWithinPct
			}
			h.Days = append(h.Days, row)
		}
	}
	return h
}

func (j *Job) put(ctx context.Context, key, contentType string, body []byte) error {
	_, err := j.S3.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(j.Bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(body),
		ContentType: aws.String(contentType),
	})
	if err != nil {
		return fmt.Errorf("fairness: put %s: %w", key, err)
	}
	return nil
}

// packStreams is the sequences export format (docs/fairness-data.md): gzip of,
// for each stream, a uint32 big-endian face count, then that many uint16
// big-endian faces in roll order.
func packStreams(streams [][]uint16) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	for _, s := range streams {
		if err := binary.Write(zw, binary.BigEndian, uint32(len(s))); err != nil {
			return nil, err
		}
		if err := binary.Write(zw, binary.BigEndian, s); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// parseDie reads a stats key's die and source. Only the RNG's sources pass:
// rows from when physical dice were counted (before 2026-12-27) are skipped.
func parseDie(die, source string) (dieKey, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(die, "d"))
	if err != nil || !strings.HasPrefix(die, "d") || n < 1 || n > 1000 || (source != Quantum && source != CSPRNG) {
		return dieKey{}, false
	}
	return dieKey{n, source}, true
}

func add(acc, faces []int) []int {
	if acc == nil {
		acc = make([]int, len(faces))
	}
	for i, f := range faces {
		acc[i] += f
	}
	return acc
}

func str(av types.AttributeValue) string {
	if s, ok := av.(*types.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

// dayFaces reads a day item's counts; faces[i] is face i+1.
func dayFaces(it map[string]types.AttributeValue, sides int) ([]int, error) {
	faces := make([]int, sides)
	for i := range faces {
		var err error
		if faces[i], err = numAttr(it[fmt.Sprintf("f%d", i+1)]); err != nil {
			return nil, fmt.Errorf("fairness: %s/%s f%d: %w", str(it["pk"]), str(it["sk"]), i+1, err)
		}
	}
	return faces, nil
}

// numAttr reads a count; a missing face is 0.
func numAttr(av types.AttributeValue) (int, error) {
	switch v := av.(type) {
	case nil:
		return 0, nil
	case *types.AttributeValueMemberN:
		return strconv.Atoi(v.Value)
	}
	return 0, fmt.Errorf("not a number: %T", av)
}
