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
}

// DB is the DynamoDB calls history makes.
type DB interface {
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

// Put stores rec under sub. A roll id that's already stored is an error,
// never an overwrite.
func (s *Store) Put(ctx context.Context, sub string, rec Record) error {
	doc, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = s.DB.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(s.Table),
		Item: map[string]types.AttributeValue{
			"pk":  &types.AttributeValueMemberS{Value: "USER#" + sub},
			"sk":  &types.AttributeValueMemberS{Value: "ROLL#" + rec.RollID},
			"doc": &types.AttributeValueMemberS{Value: string(doc)},
			"ttl": &types.AttributeValueMemberN{Value: strconv.FormatInt(rec.At.Add(Retention).Unix(), 10)},
		},
		ConditionExpression: aws.String("attribute_not_exists(pk)"),
	})
	if err != nil {
		return fmt.Errorf("history: put: %w", err)
	}
	return nil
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
		in.ExclusiveStartKey = map[string]types.AttributeValue{
			"pk": &types.AttributeValueMemberS{Value: "USER#" + sub},
			"sk": &types.AttributeValueMemberS{Value: "ROLL#" + before},
		}
	}
	out, err := s.DB.Query(ctx, in)
	if err != nil {
		return nil, "", fmt.Errorf("history: query: %w", err)
	}
	for _, it := range out.Items {
		doc, ok := it["doc"].(*types.AttributeValueMemberS)
		if !ok {
			return nil, "", errors.New("history: row without doc")
		}
		var r Record
		if err := json.Unmarshal([]byte(doc.Value), &r); err != nil {
			return nil, "", fmt.Errorf("history: decode: %w", err)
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
