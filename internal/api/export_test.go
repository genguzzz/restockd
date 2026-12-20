package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/genguzzz/restockd/internal/domain"
)

func TestExportCredentials(t *testing.T) {
	server := newTestServer(t)
	get := func(auth string) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, server.http.URL+"/api/export/credentials", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := server.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// disabled without a token
	if resp := get("Bearer "); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("export must be off without a token, got %d", resp.StatusCode)
	}
	server.api.export = "ex-tok"
	ctx := context.Background()
	if err := server.store.SaveSite(ctx, domain.Site{ID: "s1", Name: "Site One", BaseURL: "https://one.example"}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.SaveAccount(ctx, domain.Account{ID: "a1", SiteID: "s1", Label: "main",
		Credentials: domain.Credentials{Username: "u@x.org", Password: "pw1"}}); err != nil {
		t.Fatal(err)
	}
	if err := server.store.SaveAccount(ctx, domain.Account{ID: "a2", SiteID: "s1", Label: "cookie-only"}); err != nil {
		t.Fatal(err)
	}
	if resp := get("Bearer wrong"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong token %d", resp.StatusCode)
	}
	resp := get("Bearer ex-tok")
	defer resp.Body.Close()
	var out struct {
		Sites    []map[string]string `json:"sites"`
		Accounts []map[string]string `json:"accounts"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != 200 {
		t.Fatalf("decode %v status %d", err, resp.StatusCode)
	}
	if len(out.Sites) != 1 || out.Sites[0]["base_url"] != "https://one.example" {
		t.Fatalf("sites %v", out.Sites)
	}
	if len(out.Accounts) != 1 || out.Accounts[0]["password"] != "pw1" || out.Accounts[0]["username"] != "u@x.org" {
		t.Fatalf("accounts %v", out.Accounts)
	}

	// delete via export token
	del := func(auth string) int {
		req, _ := http.NewRequest(http.MethodDelete, server.http.URL+"/api/export/accounts/a1", nil)
		req.Header.Set("Authorization", auth)
		resp, err := server.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := del("Bearer wrong"); c != http.StatusNotFound {
		t.Fatalf("delete with wrong token: %d", c)
	}
	if c := del("Bearer ex-tok"); c != http.StatusOK {
		t.Fatalf("delete: %d", c)
	}
	if _, err := server.store.GetAccount(ctx, "a1"); err == nil {
		t.Fatal("account still exists")
	}
}
