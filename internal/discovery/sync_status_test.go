package discovery

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestPublishRequiresActiveWorkflowLease(t *testing.T) {
	db := openMigratedTestDatabase(t)
	now := time.Now().UTC()
	old := DiscoverySyncRun{Kind: "full", Status: "failed", StartedAt: now.Add(-time.Hour)}
	active := DiscoverySyncRun{Kind: "full", Status: "running", StartedAt: now}
	previous := UniverseBatch{BatchID: "previous", Kind: BatchKindSecurity, EffectiveDate: "2026-12-11", Status: BatchStatusPublished}
	draft := UniverseBatch{BatchID: "draft", Kind: BatchKindSecurity, EffectiveDate: "2026-12-12", Status: BatchStatusDraft}
	for _, record := range []any{&old, &active, &previous, &draft, &CurrentBatchPointer{Kind: BatchKindSecurity, BatchID: previous.BatchID}} {
		if err := db.Create(record).Error; err != nil {
			t.Fatal(err)
		}
	}
	coordinator := Coordinator{DB: db, Clock: func() time.Time { return now }}
	ctx := context.Background()
	if _, err := coordinator.publish(WithDiscoverySyncRun(ctx, old.ID), draft, 1); !errors.Is(err, errDiscoverySyncLeaseLost) {
		t.Fatalf("stale workflow publication error = %v", err)
	}
	var pointer CurrentBatchPointer
	if err := db.First(&pointer, "kind = ?", BatchKindSecurity).Error; err != nil || pointer.BatchID != previous.BatchID {
		t.Fatalf("stale workflow changed current pointer = %+v, err = %v", pointer, err)
	}
	published, err := coordinator.publish(WithDiscoverySyncRun(ctx, active.ID), draft, 1)
	if err != nil || published.Status != BatchStatusPublished {
		t.Fatalf("replacement could not publish the draft: %+v, %v", published, err)
	}
}

func TestLatestDiscoverySyncRunReturnsNewestAndAllowsEmptyState(t *testing.T) {
	db := openMigratedTestDatabase(t)
	if run, err := LatestDiscoverySyncRun(context.Background(), db); err != nil || run.ID != 0 {
		t.Fatalf("empty latest run = %#v, %v", run, err)
	}
	older := DiscoverySyncRun{Kind: "full", Status: "published", Phase: "completed", StartedAt: time.Date(2026, 7, 18, 1, 0, 0, 0, time.UTC)}
	newer := DiscoverySyncRun{Kind: "market", Status: "running", Phase: "market_prescreen", StartedAt: time.Date(2026, 7, 18, 2, 0, 0, 0, time.UTC)}
	if err := db.Create(&older).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&newer).Error; err != nil {
		t.Fatal(err)
	}
	run, err := LatestDiscoverySyncRun(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	if run.ID != newer.ID || run.Kind != "market" || run.Status != "running" {
		t.Fatalf("latest run = %#v", run)
	}
}
