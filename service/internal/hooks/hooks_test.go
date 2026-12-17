package hooks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake honours only the conditions the store writes.
type fake struct {
	rows map[[2]string]map[string]types.AttributeValue
	err  error
}

func key(m map[string]types.AttributeValue) [2]string {
	return [2]string{m["pk"].(*types.AttributeValueMemberS).Value, m["sk"].(*types.AttributeValueMemberS).Value}
}

func (f *fake) holds(cond *string, names map[string]string, vals map[string]types.AttributeValue, k [2]string) bool {
	row, exists := f.rows[k]
	switch aws.ToString(cond) {
	case "":
		return true
	case "attribute_not_exists(pk)":
		return !exists
	case "#h = :old":
		return exists && names["#h"] == "hash" && row["hash"].(*types.AttributeValueMemberS).Value == vals[":old"].(*types.AttributeValueMemberS).Value
	}
	panic("unexpected condition " + aws.ToString(cond))
}

func (f *fake) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, it := range in.TransactItems {
		if (it.Put != nil && !f.holds(it.Put.ConditionExpression, it.Put.ExpressionAttributeNames, it.Put.ExpressionAttributeValues, key(it.Put.Item))) ||
			(it.Delete != nil && !f.holds(it.Delete.ConditionExpression, it.Delete.ExpressionAttributeNames, it.Delete.ExpressionAttributeValues, key(it.Delete.Key))) {
			return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}}}
		}
	}
	for _, it := range in.TransactItems {
		if it.Put != nil {
			f.rows[key(it.Put.Item)] = it.Put.Item
		} else {
			delete(f.rows, key(it.Delete.Key))
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func (f *fake) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	if !aws.ToBool(in.ConsistentRead) {
		panic("hooks reads must be consistent")
	}
	return &dynamodb.GetItemOutput{Item: f.rows[key(in.Key)]}, nil
}

func TestHooks(t *testing.T) {
	ctx := context.Background()
	f := &fake{rows: map[[2]string]map[string]types.AttributeValue{}}
	s := &Store{DB: f, Table: "t", Now: func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) }}
	if _, err := s.Created(ctx, "alice"); !errors.Is(err, ErrNotFound) {
		t.Errorf("created before any: %v", err)
	}
	if err := s.Revoke(ctx, "alice"); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoke before any: %v", err)
	}
	first, at, err := s.Mint(ctx, "alice")
	if err != nil || !strings.HasPrefix(first, Prefix) || len(first) < len(Prefix)+40 || at.IsZero() {
		t.Fatalf("mint: %q %v %v", first, at, err)
	}
	for k, row := range f.rows {
		for _, v := range row {
			if sv, ok := v.(*types.AttributeValueMemberS); ok && strings.Contains(sv.Value, first[len(Prefix):]) {
				t.Errorf("row %v stores the token itself", k)
			}
		}
	}
	if owner, err := s.Owner(ctx, first); owner != "alice" || err != nil {
		t.Errorf("owner: %q %v", owner, err)
	}
	if got, err := s.Created(ctx, "alice"); !got.Equal(at) || err != nil {
		t.Errorf("created: %v %v", got, err)
	}
	second, _, err := s.Mint(ctx, "alice")
	if err != nil || second == first {
		t.Fatalf("re-mint: %q %v", second, err)
	}
	if _, err := s.Owner(ctx, first); !errors.Is(err, ErrNotFound) {
		t.Errorf("the replaced token still works: %v", err)
	}
	if owner, _ := s.Owner(ctx, second); owner != "alice" {
		t.Errorf("new token owner: %q", owner)
	}
	if len(f.rows) != 2 {
		t.Errorf("rows after re-mint: %d, want 2", len(f.rows))
	}
	if err := s.Revoke(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Owner(ctx, second); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoked token still works: %v", err)
	}
	if len(f.rows) != 0 {
		t.Errorf("rows after revoke: %v", f.rows)
	}
}

// A mint that races another one fails instead of orphaning a token.
func TestMintRace(t *testing.T) {
	ctx := context.Background()
	f := &fake{rows: map[[2]string]map[string]types.AttributeValue{}}
	s := &Store{DB: f, Table: "t"}
	if _, _, err := s.Mint(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	// Another mint changes the user row after this one reads it.
	g := &racing{fake: f}
	s.DB = g
	if _, _, err := s.Mint(ctx, "alice"); err == nil {
		t.Error("mint over a changed row succeeded")
	}
}

// racing changes the user row's hash right after the first read.
type racing struct {
	*fake
	done bool
}

func (r *racing) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	out, err := r.fake.GetItem(ctx, in, o...)
	if !r.done {
		r.done = true
		k := key(in.Key)
		row := map[string]types.AttributeValue{}
		for a, v := range r.rows[k] {
			row[a] = v
		}
		row["hash"] = &types.AttributeValueMemberS{Value: "raced"}
		r.rows[k] = row
	}
	return out, err
}

func TestStoreErrors(t *testing.T) {
	ctx := context.Background()
	s := &Store{DB: &fake{err: errors.New("boom")}, Table: "t"}
	if _, _, err := s.Mint(ctx, "a"); err == nil {
		t.Error("mint")
	}
	if err := s.Revoke(ctx, "a"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("revoke: %v", err)
	}
	if _, err := s.Owner(ctx, "t"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("owner: %v", err)
	}
}

// A revoke that races a mint or another revoke is "none to revoke"; one
// cancelled by throttling is an error.
func TestRevokeRace(t *testing.T) {
	ctx := context.Background()
	f := &fake{rows: map[[2]string]map[string]types.AttributeValue{}}
	s := &Store{DB: f, Table: "t"}
	if _, _, err := s.Mint(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	s.DB = &racing{fake: f}
	if err := s.Revoke(ctx, "alice"); !errors.Is(err, ErrNotFound) {
		t.Errorf("raced revoke: %v", err)
	}
	for _, code := range []string{"None", "ConditionalCheckFailed"} {
		s.DB = &throttled{fake: f, other: code}
		if err := s.Revoke(ctx, "alice"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("throttled revoke (with %s): %v", code, err)
		}
	}
}

type throttled struct {
	*fake
	other string // the other item's cancellation code
}

func (t *throttled) TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return nil, &types.TransactionCanceledException{CancellationReasons: []types.CancellationReason{{Code: aws.String("ThrottlingError")}, {Code: aws.String(t.other)}}}
}
