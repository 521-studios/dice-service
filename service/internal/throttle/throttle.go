// Package throttle counts requests per viewer IP in fixed windows, in the
// service's DynamoDB table (pk THROTTLE#ip#<ip>, sk W#<window>, expiring).
package throttle

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Updater is the one DynamoDB call the throttle makes.
type Updater interface {
	UpdateItem(context.Context, *dynamodb.UpdateItemInput, ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error)
}

// Throttle allows Max requests per IP per Window.
// ponytail: fixed windows allow up to 2x Max across a boundary; fine for a
// flood guard. Sliding windows if someone games it.
type Throttle struct {
	DB     Updater
	Table  string
	Max    int
	Window time.Duration
	Now    func() time.Time // nil = time.Now
}

// Allow counts one request from ip and reports whether it is within the
// limit. The count and the check are one conditional update, so racing
// requests can't overshoot. A request over the limit isn't counted.
func (t *Throttle) Allow(ctx context.Context, ip string) (bool, error) {
	now := time.Now
	if t.Now != nil {
		now = t.Now
	}
	secs := int64(t.Window / time.Second)
	w := now().Unix() / secs
	_, err := t.DB.UpdateItem(ctx, &dynamodb.UpdateItemInput{
		TableName: aws.String(t.Table),
		Key: map[string]types.AttributeValue{
			"pk": &types.AttributeValueMemberS{Value: "THROTTLE#ip#" + Key(ip)},
			"sk": &types.AttributeValueMemberS{Value: "W#" + strconv.FormatInt(w, 10)},
		},
		UpdateExpression:         aws.String("ADD n :one SET #ttl = :ttl"),
		ConditionExpression:      aws.String("attribute_not_exists(n) OR n < :max"),
		ExpressionAttributeNames: map[string]string{"#ttl": "ttl"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":one": &types.AttributeValueMemberN{Value: "1"},
			":max": &types.AttributeValueMemberN{Value: strconv.Itoa(t.Max)},
			":ttl": &types.AttributeValueMemberN{Value: strconv.FormatInt((w+2)*secs, 10)},
		},
	})
	var full *types.ConditionalCheckFailedException
	switch {
	case errors.As(err, &full):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// Key is the bucket an IP counts against. IPv6 is keyed by its /64, since
// one holder can rotate every address in it. A missing or unparsable IP is
// "unknown": one shared bucket, so it fails closed, not open.
func Key(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return "unknown"
	}
	if a = a.Unmap(); a.Is6() {
		return netip.PrefixFrom(a, 64).Masked().String()
	}
	return a.String()
}
