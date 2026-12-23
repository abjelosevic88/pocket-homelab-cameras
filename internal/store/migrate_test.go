package store

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
)

// An app from before 0.6.0 has the AI on without anyone asking for it: the
// upgrade switches it off once, and a later choice stays.
func TestUpgradeSwitchesAIOff(t *testing.T) {
	path, log, ctx := filepath.Join(t.TempDir(), "c.db"), slog.New(slog.NewTextHandler(io.Discard, nil)), context.Background()
	open := func() *Store {
		s, err := Open(path, log)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	u := &User{Email: "a@example.com", Name: "A", Role: "admin"}
	if err := s.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	st, _ := s.GetSettings(ctx, u.ID)
	st.AIHelp = true
	if err := s.SaveUserSettings(ctx, u.ID, st); err != nil {
		t.Fatal(err)
	}
	_ = s.DB.Close()
	s = open()
	if st, _ = s.GetSettings(ctx, u.ID); !st.AIHelp {
		t.Fatal("a restart switched the AI off")
	}
	if _, err := s.DB.Exec(`DELETE FROM schema_migrations WHERE name = '0002_ai_opt_in.sql'`); err != nil {
		t.Fatal(err)
	}
	_ = s.DB.Close()
	s = open()
	defer s.DB.Close()
	if st, _ = s.GetSettings(ctx, u.ID); st.AIHelp {
		t.Fatal("the upgrade left the AI on")
	}
}
