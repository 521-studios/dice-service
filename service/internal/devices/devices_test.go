package devices

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake honours only the exact conditions the store writes, so a changed
// expression stops being enforced and the tests fail.
type fake struct {
	rows map[[2]string]map[string]types.AttributeValue
	err  error
}

func key(m map[string]types.AttributeValue) [2]string {
	return [2]string{m["pk"].(*types.AttributeValueMemberS).Value, m["sk"].(*types.AttributeValueMemberS).Value}
}

func (f *fake) holds(cond *string, vals map[string]types.AttributeValue, k [2]string) bool {
	row, exists := f.rows[k]
	switch aws.ToString(cond) {
	case "attribute_not_exists(pk)":
		return !exists
	case "attribute_exists(pk)":
		return exists
	case "#o = :sub":
		return exists && row["owner"].(*types.AttributeValueMemberS).Value == vals[":sub"].(*types.AttributeValueMemberS).Value
	}
	panic("unexpected condition " + aws.ToString(cond))
}

func (f *fake) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	for _, it := range in.TransactItems {
		switch {
		case it.Put != nil && !f.holds(it.Put.ConditionExpression, nil, key(it.Put.Item)),
			it.Delete != nil && !f.holds(it.Delete.ConditionExpression, it.Delete.ExpressionAttributeValues, key(it.Delete.Key)):
			return nil, cancelled("ConditionalCheckFailed")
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

func cancelled(codes ...string) error {
	e := &types.TransactionCanceledException{}
	for _, c := range codes {
		e.CancellationReasons = append(e.CancellationReasons, types.CancellationReason{Code: aws.String(c)})
	}
	return e
}

func (f *fake) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &dynamodb.GetItemOutput{Item: f.rows[key(in.Key)]}, nil
}

func (f *fake) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	k := key(in.Key)
	if !f.holds(in.ConditionExpression, nil, k) {
		return nil, &types.ConditionalCheckFailedException{}
	}
	switch aws.ToString(in.UpdateExpression) {
	case "SET #n = :n":
		f.rows[k][in.ExpressionAttributeNames["#n"]] = in.ExpressionAttributeValues[":n"]
	case "SET binding = :b":
		f.rows[k]["binding"] = in.ExpressionAttributeValues[":b"]
	case "REMOVE binding":
		delete(f.rows[k], "binding")
	case "SET last_seen = :t":
		f.rows[k]["last_seen"] = in.ExpressionAttributeValues[":t"]
	case "SET last_seen = :t, battery = :b":
		f.rows[k]["last_seen"], f.rows[k]["battery"] = in.ExpressionAttributeValues[":t"], in.ExpressionAttributeValues[":b"]
	default:
		panic("unexpected update " + aws.ToString(in.UpdateExpression))
	}
	return &dynamodb.UpdateItemOutput{Attributes: f.rows[k]}, nil
}

// Query pages one row at a time, so List has to follow LastEvaluatedKey.
func (f *fake) Query(_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	pk := in.ExpressionAttributeValues[":pk"].(*types.AttributeValueMemberS).Value
	pre := in.ExpressionAttributeValues[":dev"].(*types.AttributeValueMemberS).Value
	var sks []string
	for k := range f.rows {
		if k[0] == pk && strings.HasPrefix(k[1], pre) {
			sks = append(sks, k[1])
		}
	}
	sort.Strings(sks)
	after := ""
	if in.ExclusiveStartKey != nil {
		after = key(in.ExclusiveStartKey)[1]
	}
	for _, sk := range sks {
		if sk > after {
			row := f.rows[[2]string{pk, sk}]
			return &dynamodb.QueryOutput{Items: []map[string]types.AttributeValue{row}, LastEvaluatedKey: row}, nil
		}
	}
	return &dynamodb.QueryOutput{}, nil
}

func newStore() (*Store, *fake) {
	f := &fake{rows: map[[2]string]map[string]types.AttributeValue{}}
	at := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	return &Store{DB: f, Table: "t", Now: func() time.Time { return at }}, f
}

func TestRegistry(t *testing.T) {
	ctx := context.Background()
	s, f := newStore()
	d20 := Device{PixelID: "px1", Name: "Red", Sides: 20}
	got, err := s.Register(ctx, "alice", d20)
	if err != nil || got.Name != "Red" || got.RegisteredAt.IsZero() {
		t.Fatalf("register: %+v %v", got, err)
	}
	// Same owner, same sides: idempotent, keeps the stored name.
	if again, err := s.Register(ctx, "alice", Device{PixelID: "px1", Name: "other", Sides: 20}); err != nil || again.Name != "Red" {
		t.Errorf("re-register: %+v %v", again, err)
	}
	if _, err := s.Register(ctx, "alice", Device{PixelID: "px1", Sides: 6}); !errors.Is(err, ErrTaken) {
		t.Errorf("re-register as a d6: %v", err)
	}
	if _, err := s.Register(ctx, "bob", d20); !errors.Is(err, ErrTaken) {
		t.Errorf("bob takes alice's: %v", err)
	}
	if owner, sides, err := s.Owner(ctx, "px1"); owner != "alice" || sides != 20 || err != nil {
		t.Errorf("owner: %q %d %v", owner, sides, err)
	}
	if _, _, err := s.Owner(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("owner of unregistered: %v", err)
	}
	if _, err := s.Register(ctx, "alice", Device{PixelID: "px2", Name: "Blue", Sides: 6}); err != nil {
		t.Fatal(err)
	}
	ds, err := s.List(ctx, "alice")
	if err != nil || len(ds) != 2 || ds[0].PixelID != "px1" || ds[1].Sides != 6 {
		t.Errorf("list: %+v %v", ds, err)
	}
	if ds, err := s.List(ctx, "bob"); err != nil || ds == nil || len(ds) != 0 {
		t.Errorf("bob's list: %#v %v", ds, err)
	}
	if d, err := s.Rename(ctx, "alice", "px1", "Lucky"); err != nil || d.Name != "Lucky" || d.Sides != 20 {
		t.Errorf("rename: %+v %v", d, err)
	}
	if _, err := s.Rename(ctx, "bob", "px1", "Mine"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob renames alice's: %v", err)
	}
	b := &Binding{App: "lets-roll", GameID: "7", CharacterID: "42"}
	if d, err := s.Bind(ctx, "alice", "px1", b); err != nil || d.Binding == nil || *d.Binding != *b {
		t.Errorf("bind: %+v %v", d, err)
	}
	if d, err := s.Bind(ctx, "alice", "px2", &Binding{App: "lets-roll", GameID: "7"}); err != nil || d.Binding.CharacterID != "" {
		t.Errorf("bind without a character: %+v %v", d, err)
	}
	if _, ok := f.rows[[2]string{"USER#alice", "DEVICE#px2"}]["binding"].(*types.AttributeValueMemberM).Value["character_id"]; ok {
		t.Error("an empty character_id was stored")
	}
	if _, err := s.Bind(ctx, "bob", "px1", b); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob binds alice's: %v", err)
	}
	if ds, _ := s.List(ctx, "alice"); ds[0].Binding == nil || *ds[0].Binding != *b {
		t.Errorf("listed binding: %+v", ds[0])
	}
	if d, err := s.Get(ctx, "alice", "px1"); err != nil || d.PixelID != "px1" || d.Sides != 20 || d.Binding == nil || *d.Binding != *b {
		t.Errorf("get: %+v %v", d, err)
	}
	if _, err := s.Get(ctx, "bob", "px1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob gets alice's: %v", err)
	}
	if d, err := s.Bind(ctx, "alice", "px2", nil); err != nil || d.Binding != nil {
		t.Errorf("unbind: %+v %v", d, err)
	}
	if err := s.Seen(ctx, "alice", "px1", nil); err != nil {
		t.Fatal(err)
	}
	half := 0.5
	if err := s.Seen(ctx, "alice", "px2", &half); err != nil {
		t.Fatal(err)
	}
	if err := s.Seen(ctx, "bob", "px1", nil); err == nil {
		t.Error("seen on someone else's die")
	}
	ds, _ = s.List(ctx, "alice")
	if ds[0].LastSeen == nil || ds[0].Battery != nil || ds[1].Battery == nil || *ds[1].Battery != 0.5 {
		t.Errorf("after seen: %+v", ds)
	}
	if err := s.Delete(ctx, "bob", "px1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bob releases alice's: %v", err)
	}
	if err := s.Delete(ctx, "alice", "px1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register(ctx, "bob", d20); err != nil {
		t.Errorf("bob registers it once released: %v", err)
	}
}

func TestStoreErrors(t *testing.T) {
	s, f := newStore()
	f.err = errors.New("boom")
	ctx := context.Background()
	if _, err := s.Register(ctx, "a", Device{PixelID: "p", Sides: 20}); err == nil || errors.Is(err, ErrTaken) {
		t.Errorf("register: %v", err)
	}
	if _, err := s.List(ctx, "a"); err == nil {
		t.Error("list")
	}
	if _, err := s.Rename(ctx, "a", "p", "n"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("rename: %v", err)
	}
	if err := s.Delete(ctx, "a", "p"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("delete: %v", err)
	}
	if _, err := s.Bind(ctx, "a", "p", nil); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("bind: %v", err)
	}
	if _, _, err := s.Owner(ctx, "p"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("owner: %v", err)
	}
	if _, err := s.Get(ctx, "a", "p"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("get: %v", err)
	}
}

// A transaction cancelled by throttling or a conflict is a retry, never
// "taken" or "not registered".
func TestCancelledForOtherReasons(t *testing.T) {
	ctx := context.Background()
	for _, codes := range [][]string{{"ThrottlingError", "None"}, {"None", "TransactionConflict"}, {"ConditionalCheckFailed", "ThrottlingError"}, nil} {
		s, f := newStore()
		f.err = cancelled(codes...)
		if _, err := s.Register(ctx, "a", Device{PixelID: "p", Sides: 20}); err == nil || errors.Is(err, ErrTaken) {
			t.Errorf("register %v: %v", codes, err)
		}
		if err := s.Delete(ctx, "a", "p"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("delete %v: %v", codes, err)
		}
	}
}

func TestMalformedRows(t *testing.T) {
	ctx := context.Background()
	s, f := newStore()
	f.rows[[2]string{"DEVICE#p", "DEVICE"}] = map[string]types.AttributeValue{"pk": &types.AttributeValueMemberS{Value: "DEVICE#p"}, "sk": &types.AttributeValueMemberS{Value: "DEVICE"}}
	if _, _, err := s.Owner(ctx, "p"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("owner of a lock row without owner: %v", err)
	}
	for name, row := range map[string]map[string]types.AttributeValue{
		"no name":       {"sides": &types.AttributeValueMemberN{Value: "20"}, "registered_at": &types.AttributeValueMemberS{Value: "2026-12-17T12:00:00Z"}},
		"bad sides":     {"name": &types.AttributeValueMemberS{Value: "n"}, "sides": &types.AttributeValueMemberN{Value: "x"}, "registered_at": &types.AttributeValueMemberS{Value: "2026-12-17T12:00:00Z"}},
		"bad last_seen": {"name": &types.AttributeValueMemberS{Value: "n"}, "sides": &types.AttributeValueMemberN{Value: "20"}, "registered_at": &types.AttributeValueMemberS{Value: "2026-12-17T12:00:00Z"}, "last_seen": &types.AttributeValueMemberS{Value: "noon"}},
		"bad binding":   {"name": &types.AttributeValueMemberS{Value: "n"}, "sides": &types.AttributeValueMemberN{Value: "20"}, "registered_at": &types.AttributeValueMemberS{Value: "2026-12-17T12:00:00Z"}, "binding": &types.AttributeValueMemberM{Value: map[string]types.AttributeValue{"app": &types.AttributeValueMemberS{Value: "lets-roll"}}}},
		"bad battery":   {"name": &types.AttributeValueMemberS{Value: "n"}, "sides": &types.AttributeValueMemberN{Value: "20"}, "registered_at": &types.AttributeValueMemberS{Value: "2026-12-17T12:00:00Z"}, "battery": &types.AttributeValueMemberN{Value: "x"}},
		"bad time":      {"name": &types.AttributeValueMemberS{Value: "n"}, "sides": &types.AttributeValueMemberN{Value: "20"}, "registered_at": &types.AttributeValueMemberS{Value: "noon"}},
	} {
		s, f := newStore()
		row["pk"], row["sk"] = &types.AttributeValueMemberS{Value: "USER#a"}, &types.AttributeValueMemberS{Value: "DEVICE#p"}
		f.rows[[2]string{"USER#a", "DEVICE#p"}] = row
		if _, err := s.List(ctx, "a"); err == nil {
			t.Errorf("list with %s: no error", name)
		}
	}
}
