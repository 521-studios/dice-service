// Package fairness records every die the service rolls, for the daily
// fairness job (ej33.5): exact face counts per day, die size and source
// (STATS#d<sides>#<source> / DAY#<date>, one ADD per item per roll; a named
// Pixel only under DEVSTATS#<pixel_id>#d<sides> / DAY#<date>), and each
// instance's faces in order (SEQ#d<sides>#<source>#<date> / <instance>#<n>,
// uint16 big-endian, 35-day ttl) for the runs and autocorrelation tests.
// Each user's own counts (luck.go) are separate, and the job never reads them.
package fairness

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Sources a die can be counted under. They're never pooled, and physical
// dice are never counted here at all (Devon, 2026-12-27).
const (
	Quantum = "quantum"
	CSPRNG  = "csprng"
)

const (
	// SeqRetention is how long a sequence batch is kept; the daily job has
	// copied it to S3 long before.
	SeqRetention = 35 * 24 * time.Hour
	batchFaces   = 4096
	flushEvery   = time.Minute
)

// Die is one face rolled: by the RNG, with its Source, or by a registered
// Pixel, with its Device. A Pixel's face goes only to its own counts.
type Die struct {
	Sides, Face int
	Source      string
	Device      string
}

// DB is the DynamoDB calls the recorder makes.
type DB interface {
	UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
}

// Recorder writes the counts and batches the sequences. The batches live in
// a one-slot channel, as entropy.Pool's chunk does, so there's no lock.
// ponytail: a recycled instance loses its unflushed batch; the design accepts
// that (counts are exact, sequences are a large sample).
type Recorder struct {
	db       DB
	table    string
	instance string
	now      func() time.Time
	seq      chan *batches
}

type batches struct {
	faces   map[string][]uint16 // key: SEQ pk
	n       int                 // faces held
	batch   int                 // batches this instance has flushed
	flushed time.Time
}

// New returns a recorder; instance names this process's sequence stream.
func New(db DB, table, instance string) *Recorder {
	r := &Recorder{db: db, table: table, instance: instance, now: time.Now, seq: make(chan *batches, 1)}
	r.seq <- &batches{faces: map[string][]uint16{}, flushed: r.now()}
	return r
}

// Record counts one roll's dice and adds them to the instance's sequences,
// flushing those at 4096 faces or a minute after the last flush.
func (r *Recorder) Record(ctx context.Context, dice []Die) error {
	if len(dice) == 0 {
		return nil
	}
	now := r.now().UTC()
	day := now.Format(time.DateOnly)
	if err := r.count(ctx, day, dice); err != nil {
		return err
	}
	var b *batches
	select {
	case b = <-r.seq:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { r.seq <- b }()
	for _, d := range dice {
		if d.Device != "" {
			continue
		}
		pk := fmt.Sprintf("SEQ#d%d#%s#%s", d.Sides, d.Source, day)
		b.faces[pk] = append(b.faces[pk], uint16(d.Face))
		b.n++
	}
	if b.n < batchFaces && now.Sub(b.flushed) <= flushEvery {
		return nil
	}
	return r.flush(ctx, b, now)
}

// count adds the RNG's faces to each die size and source's day item, and a
// Pixel's faces only to its own, DEVSTATS#<pixel_id>#d<sides> (a Pixel
// re-registered as another size counts as another die). The daily job's
// STATS# scan doesn't read DEVSTATS#.
func (r *Recorder) count(ctx context.Context, day string, dice []Die) error {
	groups := map[string]map[int]int{}
	add := func(pk string, face int) {
		if groups[pk] == nil {
			groups[pk] = map[int]int{}
		}
		groups[pk][face]++
	}
	for _, d := range dice {
		if d.Device != "" {
			add(devicePK(d.Device, d.Sides), d.Face)
		} else {
			add(fmt.Sprintf("STATS#d%d#%s", d.Sides, d.Source), d.Face)
		}
	}
	for pk, faces := range groups {
		if err := r.add(ctx, pk, "DAY#"+day, faces); err != nil {
			return fmt.Errorf("fairness: count %s: %w", pk, err)
		}
	}
	return nil
}

// facesPerUpdate keeps an update expression under DynamoDB's 4 KB limit: a
// face takes up to 14 bytes of it.
const facesPerUpdate = 250

// add adds faces (face: times rolled) to one item's counts.
func (r *Recorder) add(ctx context.Context, pk, sk string, faces map[int]int) error {
	keys := make([]int, 0, len(faces))
	for f := range faces {
		keys = append(keys, f)
	}
	sort.Ints(keys)
	for chunk := range slices.Chunk(keys, facesPerUpdate) {
		adds := []string{"n :n"}
		vals := map[string]types.AttributeValue{}
		total := 0
		for _, f := range chunk {
			adds = append(adds, fmt.Sprintf("f%d :f%d", f, f))
			vals[fmt.Sprintf(":f%d", f)] = num(faces[f])
			total += faces[f]
		}
		vals[":n"] = num(total)
		_, err := r.db.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName: aws.String(r.table),
			Key: map[string]types.AttributeValue{
				"pk": &types.AttributeValueMemberS{Value: pk},
				"sk": &types.AttributeValueMemberS{Value: sk},
			},
			UpdateExpression:          aws.String("ADD " + strings.Join(adds, ", ")),
			ExpressionAttributeValues: vals,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func devicePK(id string, sides int) string { return fmt.Sprintf("DEVSTATS#%s#d%d", id, sides) }

// Device is every face counted for one Pixel, whoever owned it at the time,
// with the daily job's tests on them.
func (r *Recorder) Device(ctx context.Context, id string, sides int) (Counts, error) {
	in := &dynamodb.QueryInput{
		TableName:                 aws.String(r.table),
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: devicePK(id, sides)}},
	}
	var total []int
	for {
		out, err := r.db.Query(ctx, in)
		if err != nil {
			return Counts{}, fmt.Errorf("fairness: device: %w", err)
		}
		for _, it := range out.Items {
			faces, err := dayFaces(it, sides)
			if err != nil {
				return Counts{}, err
			}
			total = add(total, faces)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return counts(total, sides), nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

// flush writes every held sequence as one item each. A batch that fails to
// write is dropped, not retried: the counts are the exact record.
func (r *Recorder) flush(ctx context.Context, b *batches, now time.Time) error {
	var errs []error
	ttl := strconv.FormatInt(now.Add(SeqRetention).Unix(), 10)
	for pk, faces := range b.faces {
		buf := make([]byte, 2*len(faces))
		for i, f := range faces {
			binary.BigEndian.PutUint16(buf[2*i:], f)
		}
		_, err := r.db.PutItem(ctx, &dynamodb.PutItemInput{
			TableName: aws.String(r.table),
			Item: map[string]types.AttributeValue{
				"pk":  &types.AttributeValueMemberS{Value: pk},
				"sk":  &types.AttributeValueMemberS{Value: fmt.Sprintf("%s#%06d", r.instance, b.batch)},
				"b":   &types.AttributeValueMemberB{Value: buf},
				"ttl": &types.AttributeValueMemberN{Value: ttl},
			},
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("fairness: flush %s: %w", pk, err))
		}
	}
	b.faces, b.n, b.flushed = map[string][]uint16{}, 0, now
	b.batch++
	return errors.Join(errs...)
}

func num(n int) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.Itoa(n)}
}
