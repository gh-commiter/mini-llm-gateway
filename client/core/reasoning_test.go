package core

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

func TestReasoningMigrationAndReplay(t *testing.T) {
	base := migrations
	dir := t.TempDir()
	migrations = base[:len(base)-1]
	t.Cleanup(func() { migrations = base })
	old := openT(t, dir)
	e := UsageEvent{ID: "old", Start: time.Now(), End: time.Now(), Model: "m", Provider: "p", Outcome: OutcomeOK, TokenSource: "unknown"}
	now := time.Now().UnixMilli() // a 1970 start would be folded away on Open (retention)
	exec(t, old, "INSERT INTO usage_events(id,start,end,device_id,provider,model,outcome,token_source) VALUES('old',?,?,'','p','m','ok','unknown')", now-1000, now)
	old.Close()
	migrations = base
	store := openT(t, dir)
	defer store.Close()
	var value sql.NullString
	if err := store.DB().QueryRow("SELECT reasoning FROM usage_events WHERE id='old'").Scan(&value); err != nil || value.Valid {
		t.Fatalf("old value=%v error=%v", value, err)
	}
	for _, c := range []struct{ id, value string }{{"off", "off"}, {"default", ""}, {"invalid", "high"}} {
		e.ID = c.id
		e.Reasoning = c.value
		raw, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var replay UsageEvent
		if err = json.Unmarshal(raw, &replay); err != nil {
			t.Fatal(err)
		}
		if err = store.ReplayUsage(ctx, []UsageEvent{replay}, nil); err != nil {
			t.Fatal(err)
		}
		if err = store.ReplayUsage(ctx, []UsageEvent{replay}, nil); err != nil {
			t.Fatal(err)
		}
		if err = store.DB().QueryRow("SELECT reasoning FROM usage_events WHERE id=?", c.id).Scan(&value); err != nil {
			t.Fatal(err)
		}
		if value.Valid != (c.value == "off") || value.Valid && value.String != "off" {
			t.Fatalf("%s: %v", c.id, value)
		}
	}
	var decoded UsageEvent
	if err := json.Unmarshal([]byte(`{"id":"legacy"}`), &decoded); err != nil || decoded.Reasoning != "" {
		t.Fatal(err, decoded)
	}
}
