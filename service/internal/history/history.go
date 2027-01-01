// Package history keeps each signed-in user's rolls for 90 days, in the
// service's DynamoDB table: pk USER#<sub>, sk ROLL#<roll_id>. Roll ids are
// ULIDs, so sk order is time order.
package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Retention is how long a roll stays in a user's history.
const Retention = 90 * 24 * time.Hour

// Record is one stored roll. Result is the roll response exactly as the
// caller got it.
type Record struct {
	RollID string          `json:"roll_id"`
	At     time.Time       `json:"at"`
	Via    string          `json:"via,omitempty"` // the service client that rolled on the user's behalf
	Result json.RawMessage `json:"result"`
	// Request is a digest of the request, kept only when the caller chose the
	// roll id, so the same id with a different request can be refused.
	Request string `json:"-"`
}

var (
	// ErrExists: Put was given a roll id that's already stored.
	ErrExists = errors.New("history: roll id already stored")
	// ErrNotFound: no such roll in this user's history.
	ErrNotFound = errors.New("history: no such roll")
)

// DB is the DynamoDB calls history makes.
type DB interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
}

type Store struct {
	DB    DB
	Table string
	Now   func() time.Time // nil = time.Now
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Put stores rec under sub. A roll id that's already stored is ErrExists,
// never an overwrite. The AWS SDK retries a write whose answer was lost, so a
// row that's exactly rec (its time is to the nanosecond) is this Put's own.
func (s *Store) Put(ctx context.Context, sub string, rec Record) error {
	doc, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	item := key(sub, rec.RollID)
	item["doc"] = &types.AttributeValueMemberS{Value: string(doc)}
	item["ttl"] = &types.AttributeValueMemberN{Value: strconv.FormatInt(rec.At.Add(Retention).Unix(), 10)}
	if rec.Request != "" {
		item["request"] = &types.AttributeValueMemberS{Value: rec.Request}
	}
	_, err = s.DB.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:           aws.String(s.Table),
		Item:                item,
		ConditionExpression: aws.String("attribute_not_exists(pk)"),

		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	})
	var exists *types.ConditionalCheckFailedException
	if errors.As(err, &exists) {
		if old, ok := exists.Item["doc"].(*types.AttributeValueMemberS); ok && old.Value == string(doc) {
			return nil
		}
		return ErrExists
	}
	if err != nil {
		return fmt.Errorf("history: put: %w", err)
	}
	return nil
}

func key(sub, rollID string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{
		"pk": &types.AttributeValueMemberS{Value: "USER#" + sub},
		"sk": &types.AttributeValueMemberS{Value: "ROLL#" + rollID},
	}
}

// Get returns one of sub's rolls, or ErrNotFound. It reads consistently, so
// it sees the roll that made a Put fail with ErrExists.
func (s *Store) Get(ctx context.Context, sub, rollID string) (Record, error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.Table),
		Key:            key(sub, rollID),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return Record{}, fmt.Errorf("history: get: %w", err)
	}
	if len(out.Item) == 0 {
		return Record{}, ErrNotFound
	}
	r, err := decode(out.Item)
	if err != nil {
		return Record{}, err
	}
	if v, ok := out.Item["request"].(*types.AttributeValueMemberS); ok {
		r.Request = v.Value
	}
	return r, nil
}

func decode(it map[string]types.AttributeValue) (Record, error) {
	var r Record
	doc, ok := it["doc"].(*types.AttributeValueMemberS)
	if !ok {
		return r, errors.New("history: row without doc")
	}
	if err := json.Unmarshal([]byte(doc.Value), &r); err != nil {
		return r, fmt.Errorf("history: decode: %w", err)
	}
	return r, nil
}

// List returns up to limit of sub's rolls, newest first, starting after the
// roll id before (or from the newest when before is ""). TTL deletion is
// lazy, so expired rows are filtered here. next is the before for the
// following page, "" at the end.
func (s *Store) List(ctx context.Context, sub, before string, limit int) (recs []Record, next string, err error) {
	in := &dynamodb.QueryInput{
		TableName:                aws.String(s.Table),
		KeyConditionExpression:   aws.String("pk = :pk AND begins_with(sk, :roll)"),
		FilterExpression:         aws.String("#ttl > :now"),
		ExpressionAttributeNames: map[string]string{"#ttl": "ttl"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk":   &types.AttributeValueMemberS{Value: "USER#" + sub},
			":roll": &types.AttributeValueMemberS{Value: "ROLL#"},
			":now":  &types.AttributeValueMemberN{Value: strconv.FormatInt(s.now().Unix(), 10)},
		},
		ScanIndexForward: aws.Bool(false),
		Limit:            aws.Int32(int32(limit)),
	}
	if before != "" {
		in.ExclusiveStartKey = key(sub, before)
	}
	out, err := s.DB.Query(ctx, in)
	if err != nil {
		return nil, "", fmt.Errorf("history: query: %w", err)
	}
	for _, it := range out.Items {
		r, err := decode(it)
		if err != nil {
			return nil, "", err
		}
		recs = append(recs, r)
	}
	// Limit counts rows read before the filter, so a page can be short and
	// still have more after it: follow LastEvaluatedKey, not len(recs).
	if sk, ok := out.LastEvaluatedKey["sk"].(*types.AttributeValueMemberS); ok {
		next = sk.Value[len("ROLL#"):]
	}
	return recs, next, nil
}
