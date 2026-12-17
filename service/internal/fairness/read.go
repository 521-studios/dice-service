package fairness

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// The public objects under fairness/ that the API serves.
const (
	LatestKey  = "latest.json"
	HistoryKey = "history.json"
)

// ErrNotFound: the job hasn't written that object yet.
var ErrNotFound = errors.New("fairness: not written yet")

// History is fairness/history.json: one row per day, die and source.
type History struct {
	Days []HistoryDay `json:"days"`
}

// HistoryDay is the cumulative count tests up to a day; a test that didn't
// run is null. The day's order tests are in history/<date>.json.
type HistoryDay struct {
	Date          string   `json:"date"`
	Die           string   `json:"die"`
	Source        string   `json:"source"`
	N             int      `json:"n"` // cumulative
	ChiSquaredP   *float64 `json:"chi_squared_p"`
	KSP           *float64 `json:"ks_p"`
	FairWithinPct *float64 `json:"fair_within_pct"`
}

// BlobReader is the S3 read the reader makes.
type BlobReader interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// Reader serves the public objects, cached per instance for CacheFor: they
// change once a day. The cache lives in a one-slot channel, so there's no
// lock. ponytail: a fetch holds the slot, so concurrent misses on one
// instance wait for it; Lambda gives each instance one request at a time.
type Reader struct {
	s3      BlobReader
	bucket  string
	now     func() time.Time
	timeout time.Duration // per fetch
	cache   chan map[string]cached
}

type cached struct {
	body []byte
	at   time.Time
}

// CacheFor is how long the reader keeps an object.
const CacheFor = 5 * time.Minute

const fetchTimeout = 3 * time.Second

// NewReader returns a reader of bucket's fairness/ objects.
func NewReader(s3 BlobReader, bucket string) *Reader {
	r := &Reader{s3: s3, bucket: bucket, now: time.Now, timeout: fetchTimeout, cache: make(chan map[string]cached, 1)}
	r.cache <- map[string]cached{}
	return r
}

// Get returns LatestKey or HistoryKey. ErrNotFound needs s3:ListBucket:
// without it S3 answers a missing key with 403, which is an error here.
func (r *Reader) Get(ctx context.Context, key string) ([]byte, error) {
	var c map[string]cached
	select {
	case c = <-r.cache:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { r.cache <- c }()
	if hit, ok := c[key]; ok && r.now().Sub(hit.at) < CacheFor {
		return hit.body, nil
	}
	// A hung read holds the slot for every request on this instance: bound it.
	fetchCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	body, err := getObject(fetchCtx, r.s3, r.bucket, "fairness/"+key)
	if err != nil {
		return nil, err
	}
	c[key] = cached{body, r.now()}
	return body, nil
}

func getObject(ctx context.Context, s BlobReader, bucket, key string) ([]byte, error) {
	out, err := s.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	var missing *s3types.NoSuchKey
	if errors.As(err, &missing) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("fairness: get %s: %w", key, err)
	}
	defer out.Body.Close()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, fmt.Errorf("fairness: read %s: %w", key, err)
	}
	return body, nil
}
