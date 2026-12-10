package api

import "testing"

import "github.com/supabase/auth/internal/models"

func TestAppMetaDataWithProject(t *testing.T) {
	base := map[string]interface{}{
		"provider":  "email",
		"tenant_id": "old",
	}

	got := appMetaDataWithProject(base, "acme")
	if got["tenant_id"] != "acme" || got["project_ref"] != "acme" {
		t.Fatalf("project metadata not injected: %#v", got)
	}
	if got["provider"] != "email" {
		t.Fatalf("existing metadata not preserved: %#v", got)
	}
	if base["tenant_id"] != "old" {
		t.Fatalf("source metadata mutated: %#v", base)
	}
}

func TestAppMetaDataWithProjectEmptyRef(t *testing.T) {
	got := appMetaDataWithProject(nil, "")
	if len(got) != 0 {
		t.Fatalf("unexpected metadata for empty project ref: %#v", got)
	}
}

func TestUserWithProjectMeta(t *testing.T) {
	user := &models.User{
		AppMetaData: models.JSONMap{"provider": "email"},
	}

	got := userWithProjectMeta(user, "acme")
	if got == user {
		t.Fatal("expected a user copy")
	}
	if got.AppMetaData["tenant_id"] != "acme" || got.AppMetaData["project_ref"] != "acme" {
		t.Fatalf("project metadata not injected: %#v", got.AppMetaData)
	}
	if _, ok := user.AppMetaData["tenant_id"]; ok {
		t.Fatalf("source user metadata mutated: %#v", user.AppMetaData)
	}
}
