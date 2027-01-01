package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/521studios/dice-service/internal/auth"
	"github.com/521studios/dice-service/internal/dice"
)

// actingLog runs f and returns the acting-as lines it logged.
func actingLog(t *testing.T, f func()) []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	old, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer func() { // SetDefault also points log at the new handler
		slog.SetDefault(old)
		log.SetOutput(out)
		log.SetFlags(flags)
	}()
	f()
	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "impersonated write" {
			lines = append(lines, m)
		}
	}
	return lines
}

// Every write made while acting as someone is logged once with who, as whom
// and in which session; a read, or a person's own write, isn't. Making a
// webhook token is refused, because it would outlive the session.
func TestActingAs(t *testing.T) {
	const binding = `{"app":"lets-roll","game_id":"g"}`
	for _, tc := range []struct {
		method, path, body string
		write, refused     bool
	}{
		{"POST", "/api/dice/roll", `{"expr":"1d6"}`, true, false},
		{"POST", "/api/dice/devices", `{"pixel_id":"p","sides":20}`, true, false},
		{"PATCH", "/api/dice/devices/p", `{"name":"n"}`, true, false},
		{"DELETE", "/api/dice/devices/p", "", true, false},
		{"PUT", "/api/dice/devices/p/binding", binding, true, false},
		{"DELETE", "/api/dice/devices/p/binding", "", true, false},
		{"POST", "/api/dice/hook", "", true, true},
		{"DELETE", "/api/dice/hook", "", true, false},
		{"GET", "/api/dice/hook", "", false, false},
		{"GET", "/api/dice/devices", "", false, false},
	} {
		for _, actor := range []string{"", "7"} {
			s := &server{
				src: func(context.Context) dice.Source { return &dice.Scripted{Faces: []int{3}} },
				identify: func(*http.Request, auth.Rules) (auth.Caller, error) {
					c := auth.Caller{Kind: auth.User, Sub: "alice"}
					if actor != "" {
						c.Actor, c.Session = actor, "s1"
					}
					return c, nil
				},
				devices: &fakeDevices{},
			}
			hk := &fakeHooks{}
			s.hooks = hk
			var code int
			var body string
			lines := actingLog(t, func() {
				rec := serve(s, tc.method, tc.path, tc.body)
				code, body = rec.Code, rec.Body.String()
			})
			name := tc.method + " " + tc.path + " actor=" + actor
			if (code == http.StatusForbidden) != (tc.refused && actor != "") || code == http.StatusUnauthorized {
				t.Errorf("%s: %d %s", name, code, body)
			}
			if want := tc.refused && actor == ""; (hk.minted == 1) != want {
				t.Errorf("%s: made %d webhook tokens", name, hk.minted)
			}
			if !tc.write || actor == "" {
				if len(lines) != 0 {
					t.Errorf("%s: logged %v", name, lines)
				}
				continue
			}
			if len(lines) != 1 {
				t.Errorf("%s: logged %v, want one line", name, lines)
				continue
			}
			for k, want := range map[string]string{"act": "7", "sub": "alice", "sid": "s1", "method": tc.method, "path": tc.path} {
				if lines[0][k] != want {
					t.Errorf("%s: %s = %v, want %s", name, k, lines[0][k], want)
				}
			}
		}
	}
}

// A service can say who is acting as the person it rolls for.
func TestRollActedBy(t *testing.T) {
	for _, tc := range []struct {
		kind auth.CallerKind
		body string
		code int
	}{
		{auth.Service, `{"expr":"1d6","on_behalf_of":"alice","acted_by":"7","acted_sid":"lr:1"}`, 200},
		{auth.Service, `{"expr":"1d6","acted_by":"7","acted_sid":"lr:1"}`, 400},
		{auth.Service, `{"expr":"1d6","on_behalf_of":"alice","acted_by":"7"}`, 400},
		{auth.Service, `{"expr":"1d6","on_behalf_of":"alice","acted_sid":"lr:1"}`, 400},
		{auth.User, `{"expr":"1d6","acted_by":"7","acted_sid":"lr:1"}`, 400},
		{auth.User, `{"expr":"1d6","on_behalf_of":"alice","acted_by":"7","acted_sid":"lr:1"}`, 400},
	} {
		lines := actingLog(t, func() {
			code, out := postAs(t, as(tc.kind, "lets-roll"), tc.body, 3)
			if _, shown := out["acted_by"]; code != tc.code || shown {
				t.Errorf("%s %s: %d %v", tc.kind, tc.body, code, out)
			}
		})
		if tc.code != 200 {
			if len(lines) != 0 {
				t.Errorf("%s %s: logged %v", tc.kind, tc.body, lines)
			}
		} else if len(lines) != 1 || lines[0]["act"] != "7" || lines[0]["sub"] != "alice" || lines[0]["sid"] != "lr:1" {
			t.Errorf("%s %s: logged %v", tc.kind, tc.body, lines)
		}
	}
}
