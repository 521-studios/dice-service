package throttle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// fake applies the update the way DynamoDB would, but only the exact
// condition and update the throttle relies on: a changed expression stops
// being enforced, so the tests fail.
type fake struct {
	n    map[string]int
	last *dynamodb.UpdateItemInput
	err  error
}

func (f *fake) UpdateItem(_ context.Context, in *dynamodb.UpdateItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.last = in
	k := in.Key["pk"].(*types.AttributeValueMemberS).Value + "|" + in.Key["sk"].(*types.AttributeValueMemberS).Value
	var max int
	for _, c := range in.ExpressionAttributeValues[":max"].(*types.AttributeValueMemberN).Value {
		max = max*10 + int(c-'0')
	}
	if aws.ToString(in.ConditionExpression) == "attribute_not_exists(n) OR n < :max" && f.n[k] >= max {
		return nil, &types.ConditionalCheckFailedException{}
	}
	if aws.ToString(in.UpdateExpression) == "ADD n :one SET #ttl = :ttl" && in.ExpressionAttributeNames["#ttl"] == "ttl" {
		f.n[k]++
	}
	return &dynamodb.UpdateItemOutput{}, nil
}

func TestAllow(t *testing.T) {
	now := time.Unix(1_000_000_400, 0) // 200 s into a 300 s window (1_000_000_200 is a boundary)
	db := &fake{n: map[string]int{}}
	th := &Throttle{DB: db, Table: "t", Max: 3, Window: 5 * time.Minute, Now: func() time.Time { return now }}
	ctx := context.Background()
	for i, want := range []bool{true, true, true, false, false} {
		if ok, err := th.Allow(ctx, "203.0.113.9"); ok != want || err != nil {
			t.Fatalf("request %d: %v %v, want %v", i, ok, err, want)
		}
	}
	if ok, _ := th.Allow(ctx, "203.0.113.10"); !ok {
		t.Error("another IP shares the bucket")
	}
	if ttl := db.last.ExpressionAttributeValues[":ttl"].(*types.AttributeValueMemberN).Value; ttl != "1000000800" {
		t.Errorf("ttl %s, want the end of the next window", ttl)
	}
	now = now.Add(100 * time.Second) // next window
	if ok, _ := th.Allow(ctx, "203.0.113.9"); !ok {
		t.Error("the next window is still full")
	}
	db.err = errors.New("boom")
	if ok, err := th.Allow(ctx, "203.0.113.9"); ok || err == nil {
		t.Errorf("store error: %v %v, want refused with the error", ok, err)
	}
}

func TestKey(t *testing.T) {
	for in, want := range map[string]string{
		"203.0.113.9":           "203.0.113.9",
		"::ffff:203.0.113.9":    "203.0.113.9",
		"2001:db8:1:2:3:4:5:6":  "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::1":  "2001:db8:1:2::/64",
		"":                      "unknown",
		"not-an-ip":             "unknown",
		"203.0.113.9, 10.0.0.1": "unknown",
	} {
		if got := Key(in); got != want {
			t.Errorf("Key(%q) = %q, want %q", in, got, want)
		}
	}
}
