package account

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"wmpfworkbench/internal/config"
)

func TestDumpModeSessionFromFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	// 构造最小 account.json（与 wxapkg-dump schema=2 一致）
	jsonData := `{"schema":2,"account":{"nick_name":"tester","avatar":"http://a","state":"online","openid":"owTESTOPENID1234","session":{"login_buffer":"BUF","ual":{"access_token":"TOK","open_id":"owTESTOPENID1234","refresh_token":"REF","login_type":"WX","scope":"snsapi_login,snsapi_runtime_pcsdk","expires_in":7200,"cookies":[["accesstoken","TOK"],["openid","owTESTOPENID1234"],["logintype","WX"]]}}}}`
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(jsonData), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	_, _ = cfg.Update(context.Background(), map[string]any{"login_mode": "dump", "selected_account": "owTESTOPENID1234"})
	s, err := New(cfg).Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.SDKToken != "TOK" || s.LoginBuffer != "BUF" {
		t.Fatalf("session=%+v", s)
	}
	if s.Pairs["openid"] != "owTESTOPENID1234" || s.Pairs["logintype"] != "WX" {
		t.Fatalf("pairs=%v", s.Pairs)
	}
	if s.Pairs["device_key"] != "default" {
		t.Fatalf("device_key must default to 'default' (buffer mint), got %q", s.Pairs["device_key"])
	}
}

func TestDumpModeRequestNoLegacyService(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	jsonData := `{"schema":2,"account":{"openid":"owTEST","state":"online","session":{"login_buffer":"BUF","ual":{"access_token":"TOK","open_id":"owTEST"}}}}`
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(jsonData), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	_, _ = cfg.Update(context.Background(), map[string]any{"login_mode": "dump"})
	r, err := New(cfg).Request(context.Background(), "/accounts", "GET", nil)
	if err != nil {
		t.Fatal(err)
	}
	items, _ := r.([]any)
	if len(items) != 1 {
		t.Fatalf("accounts=%v", r)
	}
	refreshed, err := New(cfg).Request(context.Background(), "/accounts/refresh", "POST", map[string]any{"ref": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := refreshed.(map[string]any); !ok || m["status"] != "alive" {
		t.Fatalf("refresh=%v", refreshed)
	}
}

func TestPersistDumpTokens(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	raw := `{"schema":2,"account":{"openid":"owTEST","session":{"ual":{"access_token":"OLD","refresh_token":"OLDREF","cookies":[["accesstoken","OLD"],["refreshtoken","OLDREF"]]}}}}`
	path := filepath.Join(home, "account.json")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := PersistDumpTokens("NEWTOKEN", "NEWREFRESH"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	accountObj := parsed["account"].(map[string]any)
	session := accountObj["session"].(map[string]any)
	ual := session["ual"].(map[string]any)
	if ual["access_token"] != "NEWTOKEN" || ual["refresh_token"] != "NEWREFRESH" {
		t.Fatalf("tokens not persisted: %#v", ual)
	}
	cookies := ual["cookies"].([]any)
	if cookies[0].([]any)[1] != "NEWTOKEN" || cookies[1].([]any)[1] != "NEWREFRESH" {
		t.Fatalf("cookies not updated: %#v", cookies)
	}
}

func TestAccountKeyAndSessionFor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	activeJSON := `{"schema":2,"account":{"nick_name":"accA","state":"online","openid":"owACC_A","session":{"login_buffer":"BUFA","ual":{"access_token":"TOKA","open_id":"owACC_A","refresh_token":"REFA","login_type":"WX","scope":"snsapi_runtime_pcsdk","expires_in":7200}}}}`
	otherJSON := `{"schema":2,"account":{"nick_name":"accB","state":"online","openid":"owACC_B","session":{"login_buffer":"BUFB","ual":{"access_token":"TOKB","open_id":"owACC_B","refresh_token":"REFB","login_type":"WX","scope":"snsapi_runtime_pcsdk","expires_in":7200}}}}`
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(activeJSON), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "accounts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "accounts", "owACC_B.json"), []byte(otherJSON), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(t.TempDir(), "config.json"))
	_, _ = cfg.Update(context.Background(), map[string]any{"login_mode": "dump"})
	client := New(cfg)

	if key := client.AccountKey(context.Background()); key != "owACC_A" {
		t.Fatalf("AccountKey = %q, want owACC_A", key)
	}
	sB, err := client.SessionFor(context.Background(), "owACC_B")
	if err != nil {
		t.Fatalf("SessionFor(owACC_B): %v", err)
	}
	if sB.SDKToken != "TOKB" || sB.LoginBuffer != "BUFB" || sB.Pairs["openid"] != "owACC_B" {
		t.Fatalf("unexpected SessionFor(owACC_B): %+v", sB)
	}
	if _, err := client.SessionFor(context.Background(), "../account"); err == nil {
		t.Fatalf("expected path traversal accountID to fail")
	}
	if err := PersistDumpTokensFor("owACC_B", "NEW_B", "NEW_REFB"); err != nil {
		t.Fatalf("PersistDumpTokensFor: %v", err)
	}
	sB2, err := client.SessionFor(context.Background(), "owACC_B")
	if err != nil {
		t.Fatal(err)
	}
	if sB2.SDKToken != "NEW_B" || sB2.Pairs["refreshtoken"] != "NEW_REFB" {
		t.Fatalf("owACC_B tokens not persisted: %+v", sB2)
	}
	// Active account A must remain untouched when persisting for B.
	sA, err := client.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sA.SDKToken != "TOKA" {
		t.Fatalf("account A unexpectedly modified: %+v", sA)
	}
}
