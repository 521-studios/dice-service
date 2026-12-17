// Package hooks keeps each user's Pixels webhook token: the phone app posts
// rolls to /api/dice/pixels/webhook/<token>. Only its SHA-256 is stored, in
// two rows written together: HOOK#<hash> / HOOK (the owner, read on every
// webhook) and USER#<sub> / HOOK (the hash and when it was made, so the
// owner can replace or revoke it).
package hooks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// ErrNotFound: no such token, or the user has none.
var ErrNotFound = errors.New("hooks: no hook token")

// Prefix starts every token, so one is recognisable in a leak scan.
const Prefix = "521_hook_"

type DB interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

type Store struct {
	DB    DB
	Table string
	Now   func() time.Time // nil = time.Now
}

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func hookKey(hash string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str("HOOK#" + hash), "sk": str("HOOK")}
}

func userKey(sub string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str("USER#" + sub), "sk": str("HOOK")}
}

func hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// Mint makes sub a new token, replacing any old one, and returns it: this is
// the only time it's seen.
func (s *Store) Mint(ctx context.Context, sub string) (token string, at time.Time, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, fmt.Errorf("hooks: %w", err)
	}
	token = Prefix + base64.RawURLEncoding.EncodeToString(b)
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	at = now().UTC().Truncate(time.Second)
	old, _, err := s.current(ctx, sub)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return "", time.Time{}, err
	}
	row := userKey(sub)
	row["hash"], row["created_at"] = str(hash(token)), str(at.Format(time.RFC3339))
	// The user row's condition makes a concurrent mint fail rather than leave
	// a token behind that nothing points to.
	put := &types.Put{TableName: aws.String(s.Table), Item: row, ConditionExpression: aws.String("attribute_not_exists(pk)")}
	if old != "" {
		put.ConditionExpression = aws.String("#h = :old")
		put.ExpressionAttributeNames = map[string]string{"#h": "hash"}
		put.ExpressionAttributeValues = map[string]types.AttributeValue{":old": str(old)}
	}
	lock := hookKey(hash(token))
	lock["owner"] = str(sub)
	items := []types.TransactWriteItem{
		{Put: put},
		{Put: &types.Put{TableName: aws.String(s.Table), Item: lock, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
	}
	if old != "" {
		items = append(items, types.TransactWriteItem{Delete: &types.Delete{TableName: aws.String(s.Table), Key: hookKey(old)}})
	}
	if _, err := s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: items}); err != nil {
		return "", time.Time{}, fmt.Errorf("hooks: mint: %w", err)
	}
	return token, at, nil
}

// Revoke deletes sub's token.
func (s *Store) Revoke(ctx context.Context, sub string) error {
	old, _, err := s.current(ctx, sub)
	if err != nil {
		return err
	}
	_, err = s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Delete: &types.Delete{
			TableName: aws.String(s.Table), Key: userKey(sub),
			ConditionExpression:       aws.String("#h = :old"),
			ExpressionAttributeNames:  map[string]string{"#h": "hash"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":old": str(old)},
		}},
		{Delete: &types.Delete{TableName: aws.String(s.Table), Key: hookKey(old)}},
	}})
	if conditionFailed(err) { // revoked or replaced since we read it
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("hooks: revoke: %w", err)
	}
	return nil
}

// conditionFailed says a transaction was cancelled only because a condition
// didn't hold, not by throttling or a conflict (devices has the same rule).
func conditionFailed(err error) bool {
	var e *types.TransactionCanceledException
	if !errors.As(err, &e) {
		return false
	}
	failed := false
	for _, r := range e.CancellationReasons {
		switch aws.ToString(r.Code) {
		case "", "None":
		case "ConditionalCheckFailed":
			failed = true
		default:
			return false
		}
	}
	return failed
}

// Created says when sub's token was made.
func (s *Store) Created(ctx context.Context, sub string) (time.Time, error) {
	_, at, err := s.current(ctx, sub)
	return at, err
}

// Owner is whose token this is. It reads consistently, so a revoked token
// stops working at once.
func (s *Store) Owner(ctx context.Context, token string) (string, error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: hookKey(hash(token)), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return "", fmt.Errorf("hooks: owner: %w", err)
	}
	if out.Item == nil {
		return "", ErrNotFound
	}
	o, ok := out.Item["owner"].(*types.AttributeValueMemberS)
	if !ok {
		return "", errors.New("hooks: malformed hook row")
	}
	return o.Value, nil
}

func (s *Store) current(ctx context.Context, sub string) (hash string, at time.Time, err error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: userKey(sub), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("hooks: get: %w", err)
	}
	if out.Item == nil {
		return "", time.Time{}, ErrNotFound
	}
	h, ok1 := out.Item["hash"].(*types.AttributeValueMemberS)
	c, ok2 := out.Item["created_at"].(*types.AttributeValueMemberS)
	if !ok1 || !ok2 {
		return "", time.Time{}, errors.New("hooks: malformed user row")
	}
	at, err = time.Parse(time.RFC3339, c.Value)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("hooks: created_at: %w", err)
	}
	return h.Value, at, nil
}
