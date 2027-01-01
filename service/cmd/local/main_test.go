package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/521-studios/dice-service/service/internal/fairness"
)

func TestDirStats(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, fairness.LatestKey), []byte(`{"date":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	d := dirStats(dir)
	if b, err := d.Get(context.Background(), fairness.LatestKey); err != nil || string(b) != `{"date":"x"}` {
		t.Errorf("Get: %q %v", b, err)
	}
	if _, err := d.Get(context.Background(), fairness.HistoryKey); !errors.Is(err, fairness.ErrNotFound) {
		t.Errorf("missing file: %v, want ErrNotFound", err)
	}
	if u, _ := d.URL(context.Background(), "export/2026-12-17/counts.csv"); u != "/local-fairness/export/2026-12-17/counts.csv" {
		t.Errorf("URL: %q", u)
	}
}
