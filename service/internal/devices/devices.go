// Package devices is the Pixels registry: each physical die belongs to one
// user at a time. Two rows per device, written together in one transaction:
// DEVICE#<pixel_id> / DEVICE holds the owner and sides (the ownership lock,
// read when a roll names the device), and USER#<sub> / DEVICE#<pixel_id>
// holds what the owner sees and lists.
package devices

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

var (
	// ErrTaken: the Pixel is registered to someone else, or to the caller
	// with a different die size.
	ErrTaken = errors.New("devices: already registered")
	// ErrNotFound: the Pixel isn't registered, or not to the caller.
	ErrNotFound = errors.New("devices: not registered")
)

type Device struct {
	PixelID      string     `json:"pixel_id"`
	Name         string     `json:"name"`
	Sides        int        `json:"sides"`
	RegisteredAt time.Time  `json:"registered_at"`
	LastSeen     *time.Time `json:"last_seen,omitempty"` // last webhook roll
	Battery      *float64   `json:"battery,omitempty"`   // 0 to 1, as of LastSeen
	Binding      *Binding   `json:"binding,omitempty"`   // where webhook rolls are forwarded
}

// Binding sends a device's webhook rolls to a table in another app.
type Binding struct {
	App         string `json:"app"` // "lets-roll"
	GameID      string `json:"game_id"`
	CharacterID string `json:"character_id,omitempty"`
}

// DB is the DynamoDB calls the registry makes.
type DB interface {
	GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
	Query(context.Context, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
	UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
	TransactWriteItems(context.Context, *dynamodb.TransactWriteItemsInput, ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error)
}

type Store struct {
	DB    DB
	Table string
	Now   func() time.Time // nil = time.Now
}

func str(v string) types.AttributeValue { return &types.AttributeValueMemberS{Value: v} }

func lockKey(id string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str("DEVICE#" + id), "sk": str("DEVICE")}
}

func userKey(sub, id string) map[string]types.AttributeValue {
	return map[string]types.AttributeValue{"pk": str("USER#" + sub), "sk": str("DEVICE#" + id)}
}

// Register gives d to sub. Registering a Pixel sub already has, with the same
// sides, returns the stored device unchanged, so a client can register on
// every start.
func (s *Store) Register(ctx context.Context, sub string, d Device) (Device, error) {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	d.RegisteredAt = now().UTC().Truncate(time.Second)
	sides := &types.AttributeValueMemberN{Value: strconv.Itoa(d.Sides)}
	lock := lockKey(d.PixelID)
	lock["owner"], lock["sides"] = str(sub), sides
	row := userKey(sub, d.PixelID)
	row["name"], row["sides"], row["registered_at"] = str(d.Name), sides, str(d.RegisteredAt.Format(time.RFC3339))
	_, err := s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Put: &types.Put{TableName: aws.String(s.Table), Item: lock, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
		{Put: &types.Put{TableName: aws.String(s.Table), Item: row, ConditionExpression: aws.String("attribute_not_exists(pk)")}},
	}})
	if !conditionFailed(err) {
		if err != nil {
			return Device{}, fmt.Errorf("devices: register: %w", err)
		}
		return d, nil
	}
	have, err := s.get(ctx, sub, d.PixelID)
	switch {
	case errors.Is(err, ErrNotFound):
		return Device{}, ErrTaken
	case err != nil:
		return Device{}, err
	case have.Sides != d.Sides:
		return Device{}, ErrTaken
	}
	return have, nil
}

// List returns sub's devices in pixel id order.
func (s *Store) List(ctx context.Context, sub string) ([]Device, error) {
	in := &dynamodb.QueryInput{
		TableName:              aws.String(s.Table),
		KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :dev)"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk": str("USER#" + sub), ":dev": str("DEVICE#"),
		},
	}
	ds := []Device{}
	for {
		out, err := s.DB.Query(ctx, in)
		if err != nil {
			return nil, fmt.Errorf("devices: list: %w", err)
		}
		for _, it := range out.Items {
			d, err := decode(it)
			if err != nil {
				return nil, err
			}
			ds = append(ds, d)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return ds, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

// Rename sets the name of one of sub's devices.
func (s *Store) Rename(ctx context.Context, sub, id, name string) (Device, error) {
	out, err := s.DB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 aws.String(s.Table),
		Key:                       userKey(sub, id),
		UpdateExpression:          aws.String("SET #n = :n"),
		ConditionExpression:       aws.String("attribute_exists(pk)"),
		ExpressionAttributeNames:  map[string]string{"#n": "name"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":n": str(name)},
		ReturnValues:              types.ReturnValueAllNew,
	})
	var cond *types.ConditionalCheckFailedException
	if errors.As(err, &cond) {
		return Device{}, ErrNotFound
	}
	if err != nil {
		return Device{}, fmt.Errorf("devices: rename: %w", err)
	}
	return decode(out.Attributes)
}

// Bind sets where one of sub's devices forwards its webhook rolls; nil
// clears it.
func (s *Store) Bind(ctx context.Context, sub, id string, b *Binding) (Device, error) {
	in := &dynamodb.UpdateItemInput{
		TableName:           aws.String(s.Table),
		Key:                 userKey(sub, id),
		UpdateExpression:    aws.String("REMOVE binding"),
		ConditionExpression: aws.String("attribute_exists(pk)"),
		ReturnValues:        types.ReturnValueAllNew,
	}
	if b != nil {
		m := map[string]types.AttributeValue{"app": str(b.App), "game_id": str(b.GameID)}
		if b.CharacterID != "" {
			m["character_id"] = str(b.CharacterID)
		}
		in.UpdateExpression = aws.String("SET binding = :b")
		in.ExpressionAttributeValues = map[string]types.AttributeValue{":b": &types.AttributeValueMemberM{Value: m}}
	}
	out, err := s.DB.UpdateItem(ctx, in)
	var cond *types.ConditionalCheckFailedException
	if errors.As(err, &cond) {
		return Device{}, ErrNotFound
	}
	if err != nil {
		return Device{}, fmt.Errorf("devices: bind: %w", err)
	}
	return decode(out.Attributes)
}

// Get reads one of sub's devices (consistently: a binding just set counts).
func (s *Store) Get(ctx context.Context, sub, id string) (Device, error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: userKey(sub, id), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return Device{}, fmt.Errorf("devices: get: %w", err)
	}
	if out.Item == nil {
		return Device{}, ErrNotFound
	}
	return decode(out.Item)
}

// Seen notes a webhook roll from one of sub's devices, with its battery
// level if the app sent one.
func (s *Store) Seen(ctx context.Context, sub, id string, battery *float64) error {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	set, vals := "SET last_seen = :t", map[string]types.AttributeValue{":t": str(now().UTC().Truncate(time.Second).Format(time.RFC3339))}
	if battery != nil {
		set += ", battery = :b"
		vals[":b"] = &types.AttributeValueMemberN{Value: strconv.FormatFloat(*battery, 'f', -1, 64)}
	}
	_, err := s.DB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName:                 aws.String(s.Table),
		Key:                       userKey(sub, id),
		UpdateExpression:          aws.String(set),
		ConditionExpression:       aws.String("attribute_exists(pk)"),
		ExpressionAttributeValues: vals,
	})
	if err != nil {
		return fmt.Errorf("devices: seen: %w", err)
	}
	return nil
}

// Delete releases one of sub's devices, so anyone can register it.
func (s *Store) Delete(ctx context.Context, sub, id string) error {
	_, err := s.DB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{TransactItems: []types.TransactWriteItem{
		{Delete: &types.Delete{
			TableName: aws.String(s.Table), Key: lockKey(id),
			ConditionExpression:       aws.String("#o = :sub"),
			ExpressionAttributeNames:  map[string]string{"#o": "owner"},
			ExpressionAttributeValues: map[string]types.AttributeValue{":sub": str(sub)},
		}},
		{Delete: &types.Delete{TableName: aws.String(s.Table), Key: userKey(sub, id), ConditionExpression: aws.String("attribute_exists(pk)")}},
	}})
	if conditionFailed(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("devices: delete: %w", err)
	}
	return nil
}

// Owner says who a Pixel belongs to and its sides, for checking a roll.
func (s *Store) Owner(ctx context.Context, id string) (owner string, sides int, err error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: lockKey(id), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return "", 0, fmt.Errorf("devices: owner: %w", err)
	}
	if out.Item == nil {
		return "", 0, ErrNotFound
	}
	o, ok1 := out.Item["owner"].(*types.AttributeValueMemberS)
	n, ok2 := out.Item["sides"].(*types.AttributeValueMemberN)
	if !ok1 || !ok2 {
		return "", 0, errors.New("devices: malformed lock row")
	}
	sides, err = strconv.Atoi(n.Value)
	return o.Value, sides, err
}

// conditionFailed says a transaction was cancelled only because a condition
// didn't hold. A conflict or throttling cancels it too, and that's a retry,
// not a 404 or 409.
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

func (s *Store) get(ctx context.Context, sub, id string) (Device, error) {
	out, err := s.DB.GetItem(ctx, &dynamodb.GetItemInput{TableName: aws.String(s.Table), Key: userKey(sub, id), ConsistentRead: aws.Bool(true)})
	if err != nil {
		return Device{}, fmt.Errorf("devices: get: %w", err)
	}
	if out.Item == nil {
		return Device{}, ErrNotFound
	}
	return decode(out.Item)
}

func decode(it map[string]types.AttributeValue) (Device, error) {
	sk, ok1 := it["sk"].(*types.AttributeValueMemberS)
	name, ok2 := it["name"].(*types.AttributeValueMemberS)
	n, ok3 := it["sides"].(*types.AttributeValueMemberN)
	at, ok4 := it["registered_at"].(*types.AttributeValueMemberS)
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return Device{}, errors.New("devices: malformed device row")
	}
	sides, err := strconv.Atoi(n.Value)
	if err != nil {
		return Device{}, fmt.Errorf("devices: sides: %w", err)
	}
	t, err := time.Parse(time.RFC3339, at.Value)
	if err != nil {
		return Device{}, fmt.Errorf("devices: registered_at: %w", err)
	}
	d := Device{PixelID: sk.Value[len("DEVICE#"):], Name: name.Value, Sides: sides, RegisteredAt: t}
	if v, ok := it["last_seen"].(*types.AttributeValueMemberS); ok {
		seen, err := time.Parse(time.RFC3339, v.Value)
		if err != nil {
			return Device{}, fmt.Errorf("devices: last_seen: %w", err)
		}
		d.LastSeen = &seen
	}
	if v, ok := it["battery"].(*types.AttributeValueMemberN); ok {
		b, err := strconv.ParseFloat(v.Value, 64)
		if err != nil {
			return Device{}, fmt.Errorf("devices: battery: %w", err)
		}
		d.Battery = &b
	}
	if v, ok := it["binding"].(*types.AttributeValueMemberM); ok {
		app, ok1 := v.Value["app"].(*types.AttributeValueMemberS)
		game, ok2 := v.Value["game_id"].(*types.AttributeValueMemberS)
		if !ok1 || !ok2 {
			return Device{}, errors.New("devices: malformed binding")
		}
		d.Binding = &Binding{App: app.Value, GameID: game.Value}
		if c, ok := v.Value["character_id"].(*types.AttributeValueMemberS); ok {
			d.Binding.CharacterID = c.Value
		}
	}
	return d, nil
}
