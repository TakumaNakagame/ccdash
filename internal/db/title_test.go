package db

import (
	"context"
	"testing"

	"github.com/TakumaNakagame/ccdash/internal/model"
)

func TestSetTitleIfEmpty(t *testing.T) {
	d := openTest(t)
	ctx := context.Background()
	if err := d.UpsertSession(ctx, &model.Session{SessionID: "t1", Cwd: "/x", Status: model.StatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetTitleIfEmpty(ctx, "t1", "first prompt"); err != nil {
		t.Fatal(err)
	}
	if err := d.SetTitleIfEmpty(ctx, "t1", "second prompt"); err != nil {
		t.Fatal(err)
	}
	s, _, _ := d.GetSession(ctx, "t1")
	if s.Title != "first prompt" {
		t.Fatalf("title = %q, want the first prompt kept", s.Title)
	}
}
