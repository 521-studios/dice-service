package entropy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/oklog/ulid/v2"
)

const (
	// One ANU call (hex16, 1024 x 10 blocks) is 20,480 bytes: a full pool.
	ChunkSize = 256
	Capacity  = 20480 / ChunkSize
	// Low is "below 10%": the stream filter in terraform matches these levels.
	Low = Capacity / 10

	leasePK  = "ENTROPY_REFILL"
	budgetPK = "ENTROPY_BUDGET#" // + yyyy-mm
	onlySK   = "-"

	// EmptyMarker is logged when the daily check finds the pool empty; the
	// entropy-empty alarm counts it.
	EmptyMarker = "ENTROPY_EMPTY"
)

type RefillDB interface {
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
	BatchWriteItem(context.Context, *dynamodb.BatchWriteItemInput, ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}

// Refiller tops the pool up from ANU. Requests never call ANU: only the
// stream (level dropped below Low) and the daily job run this.
type Refiller struct {
	DB    RefillDB
	Table string
	Fetch func(context.Context) ([]byte, error) // one ANU call
	Cap   int                                   // ANU calls a calendar month (the free key allows 100)
	Now   func() time.Time
}

// Run recounts the pool, corrects the level counter and, if the pool is
// below Low and this month's budget allows, spends one ANU call on it.
// daily marks the scheduled run, which reports an empty pool for the alarm.
func (r *Refiller) Run(ctx context.Context, daily bool) error {
	now := r.Now()
	if ok, err := r.cond(ctx, leasePK, "SET #u = :until", "attribute_not_exists(#u) OR #u < :now",
		map[string]string{"#u": "until"},
		map[string]types.AttributeValue{":until": num(now.Add(2 * time.Minute).Unix()), ":now": num(now.Unix())}); err != nil || !ok {
		return err // another refill is running (or backing off)
	}
	n, err := r.count(ctx)
	if err != nil {
		return err
	}
	if n < Low {
		var added int
		added, err = r.refill(ctx, now)
		if added > 0 {
			var cerr error
			if n, cerr = r.count(ctx); cerr != nil {
				return errors.Join(err, cerr)
			}
		}
	}
	_, e := r.cond(ctx, LevelPK, "SET #l = :n", "attribute_not_exists(#l) OR #l <> :n",
		map[string]string{"#l": "level"}, map[string]types.AttributeValue{":n": num(int64(n))})
	err = errors.Join(err, e)
	log.Printf("entropy: pool has %d of %d chunks", n, Capacity)
	if daily && n == 0 {
		log.Print(EmptyMarker)
	}
	return err
}

// refill spends one budgeted ANU call and writes it as chunks.
func (r *Refiller) refill(ctx context.Context, now time.Time) (int, error) {
	if r.Fetch == nil || r.Cap <= 0 {
		return 0, nil
	}
	// Before spending, hold the lease for an hour: an ANU failure, or a
	// timeout mid-call, can't be followed by another call for an hour.
	if _, err := r.cond(ctx, leasePK, "SET #u = :until", "", map[string]string{"#u": "until"},
		map[string]types.AttributeValue{":until": num(now.Add(time.Hour).Unix())}); err != nil {
		return 0, err
	}
	month := now.UTC().Format("2006-01")
	ok, err := r.cond(ctx, budgetPK+month, "ADD #c :one SET #ttl = :ttl", "attribute_not_exists(#c) OR #c < :cap",
		map[string]string{"#c": "calls", "#ttl": "ttl"},
		map[string]types.AttributeValue{":one": num(1), ":cap": num(int64(r.Cap)), ":ttl": num(now.AddDate(0, 2, 0).Unix())})
	if err != nil {
		return 0, err
	}
	if !ok {
		log.Printf("entropy: ANU budget used up for %s (%d calls)", month, r.Cap)
		return 0, nil
	}
	b, err := r.Fetch(ctx)
	if err != nil {
		return 0, fmt.Errorf("anu: %w", err)
	}
	var reqs []types.WriteRequest
	for ; len(b) >= ChunkSize; b = b[ChunkSize:] {
		reqs = append(reqs, types.WriteRequest{PutRequest: &types.PutRequest{Item: map[string]types.AttributeValue{
			"pk":    &types.AttributeValueMemberS{Value: ChunkPK},
			"sk":    &types.AttributeValueMemberS{Value: ulid.MustNew(ulid.Timestamp(now), rand.Reader).String()},
			"bytes": &types.AttributeValueMemberB{Value: b[:ChunkSize]},
		}}})
	}
	written := 0
	for len(reqs) > 0 {
		batch := reqs[:min(25, len(reqs))]
		reqs = reqs[len(batch):]
		// ponytail: unprocessed items get one retry, then their bytes are dropped.
		for try := 0; len(batch) > 0 && try < 2; try++ {
			out, err := r.DB.BatchWriteItem(ctx, &dynamodb.BatchWriteItemInput{RequestItems: map[string][]types.WriteRequest{r.Table: batch}})
			if err != nil {
				return written, err
			}
			left := out.UnprocessedItems[r.Table]
			written += len(batch) - len(left)
			batch = left
		}
		if len(batch) > 0 {
			log.Printf("entropy: dropped %d unwritten chunks", len(batch))
		}
	}
	log.Printf("entropy: refilled %d chunks from ANU", written)
	return written, nil
}

func (r *Refiller) count(ctx context.Context) (int, error) {
	n := 0
	var start map[string]types.AttributeValue
	for {
		out, err := r.DB.Query(ctx, &dynamodb.QueryInput{
			TableName:                 &r.Table,
			KeyConditionExpression:    aws.String("pk = :pk"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: ChunkPK}},
			Select:                    types.SelectCount,
			ConsistentRead:            aws.Bool(true), // it sets the level right after the writes
			ExclusiveStartKey:         start,
		})
		if err != nil {
			return 0, err
		}
		n += int(out.Count)
		if start = out.LastEvaluatedKey; start == nil {
			return n, nil
		}
	}
}

// cond runs a conditional update on the single item pk/"-" (or pk/LEVEL for
// the level). It reports false when the condition failed.
func (r *Refiller) cond(ctx context.Context, pk, update, condition string, names map[string]string, values map[string]types.AttributeValue) (bool, error) {
	sk := onlySK
	if pk == LevelPK {
		sk = LevelSK
	}
	in := &dynamodb.UpdateItemInput{
		TableName:                 &r.Table,
		Key:                       map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: pk}, "sk": &types.AttributeValueMemberS{Value: sk}},
		UpdateExpression:          &update,
		ExpressionAttributeNames:  names,
		ExpressionAttributeValues: values,
	}
	if condition != "" {
		in.ConditionExpression = &condition
	}
	_, err := r.DB.UpdateItem(ctx, in)
	var failed *types.ConditionalCheckFailedException
	if errors.As(err, &failed) {
		return false, nil
	}
	return err == nil, err
}

func num(n int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(n, 10)}
}

// ANU is the keyed AQN API: https://quantumnumbers.anu.edu.au/documentation.
type ANU struct {
	URL    string // https://api.quantumnumbers.anu.edu.au
	Key    func(context.Context) (string, error)
	Client *http.Client
}

// Fetch asks for the most one call returns: 1024 hex16 strings of 10 blocks.
// Every string must be hex; anything else is an error and nothing is written.
func (a ANU) Fetch(ctx context.Context) ([]byte, error) {
	key, err := a.Key(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL+"?length=1024&type=hex16&size=10", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-api-key", key)
	resp, err := a.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		Success bool     `json:"success"`
		Data    []string `json:"data"`
		Message string   `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, fmt.Errorf("status %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || !body.Success {
		return nil, fmt.Errorf("status %d, success %t: %q", resp.StatusCode, body.Success, body.Message)
	}
	var out []byte
	for _, s := range body.Data {
		b, err := hex.DecodeString(s)
		if err != nil {
			return nil, fmt.Errorf("data is not hex: %w", err)
		}
		out = append(out, b...)
	}
	return out, nil
}
