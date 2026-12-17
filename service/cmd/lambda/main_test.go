package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

func TestRoute(t *testing.T) {
	stream := func(levels ...string) string {
		var recs []string
		for _, l := range levels {
			recs = append(recs, fmt.Sprintf(`{"eventSource":"aws:dynamodb","dynamodb":{"NewImage":{"level":{"N":%q}}}}`, l))
		}
		return `{"Records":[` + strings.Join(recs, ",") + `]}`
	}
	for _, tc := range []struct {
		name, event string
		api         bool
		refill      string // "", "stream", "daily"
	}{
		{"http", `{"version":"2.0","rawPath":"/api/dice/healthz","requestContext":{"http":{"method":"GET"}}}`, true, ""},
		{"daily", `{"source":"aws.events","detail-type":"Scheduled Event"}`, false, "daily"},
		{"low level", stream("9", "7"), false, "stream"},
		{"refilled since", stream("7", "80"), false, ""},
		{"at Low", stream("8"), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, refill := false, ""
			h := route(func(context.Context, events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
				api = true
				return events.APIGatewayV2HTTPResponse{}, nil
			}, func(_ context.Context, daily bool) error {
				refill = map[bool]string{true: "daily", false: "stream"}[daily]
				return fmt.Errorf("logged, not returned")
			})
			if _, err := h(context.Background(), json.RawMessage(tc.event)); err != nil {
				t.Fatal(err)
			}
			if api != tc.api || refill != tc.refill {
				t.Fatalf("api %v refill %q", api, refill)
			}
		})
	}
}

func TestFairnessDate(t *testing.T) {
	now := time.Date(2026, 12, 17, 0, 30, 0, 0, time.FixedZone("x", -8*3600)) // 08:30 UTC
	if got := fairnessDate("", now); got != "2026-12-16" {
		t.Errorf("default date %s, want yesterday UTC", got)
	}
	if got := fairnessDate("2026-01-02", now); got != "2026-01-02" {
		t.Errorf("asked date %s", got)
	}
}
