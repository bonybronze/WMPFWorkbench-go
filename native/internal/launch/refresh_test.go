package launch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"wmpfworkbench/internal/account"
)

func TestRefreshAndApplySingleflightConcurrent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)
	raw := `{"schema":2,"account":{"openid":"owSF1","session":{"ual":{"access_token":"OLD_ACC","refresh_token":"OLD_REF","cookies":[["accesstoken","OLD_ACC"],["refreshtoken","OLD_REF"]]}}}}`
	if err := os.WriteFile(filepath.Join(home, "account.json"), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pc_yyb/pcyyb_refresh_token" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		calls.Add(1)
		time.Sleep(80 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret":  0,
			"code": 0,
			"user_info": map[string]any{
				"access_token":  "NEW_ACC",
				"refresh_token": "NEW_REF",
				"openid":        "owSF1",
			},
		})
	}))
	defer srv.Close()

	client := &Client{HTTP: srv.Client(), Endpoint: srv.URL}

	const n = 5
	var wg sync.WaitGroup
	errs := make([]error, n)
	sessions := make([]account.Session, n)
	for i := 0; i < n; i++ {
		sessions[i] = account.Session{
			Cookie:   "accesstoken=OLD_ACC; refreshtoken=OLD_REF",
			SDKToken: "OLD_ACC",
			Pairs: map[string]string{
				"openid":       "owSF1",
				"accesstoken":  "OLD_ACC",
				"refreshtoken": "OLD_REF",
				"logintype":    "WX",
			},
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = client.refreshAndApply(context.Background(), &sessions[idx])
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d failed: %v", i, errs[i])
		}
		if sessions[i].SDKToken != "NEW_ACC" || sessions[i].Pairs["refreshtoken"] != "NEW_REF" {
			t.Fatalf("caller %d tokens mismatch: %+v", i, sessions[i])
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 upstream refresh call, got %d", got)
	}

	// A staggered caller still holding OLD_ACC must reuse the just-rotated tokens
	// instead of sending a second refresh with the already-rotated OLD_REF.
	staggered := account.Session{
		Cookie:   "accesstoken=OLD_ACC; refreshtoken=OLD_REF",
		SDKToken: "OLD_ACC",
		Pairs: map[string]string{
			"openid":       "owSF1",
			"accesstoken":  "OLD_ACC",
			"refreshtoken": "OLD_REF",
			"logintype":    "WX",
		},
	}
	if err := client.refreshAndApply(context.Background(), &staggered); err != nil {
		t.Fatalf("staggered caller failed: %v", err)
	}
	if staggered.SDKToken != "NEW_ACC" || staggered.Pairs["refreshtoken"] != "NEW_REF" {
		t.Fatalf("staggered caller did not reuse rotated tokens: %+v", staggered)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("staggered caller triggered extra refresh call: got %d", got)
	}
}

func TestRefreshAndApplyDistinctOpenIDs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WXAPKG_REMOTE_HOME", home)

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		openID := r.Header.Get("Ual-Access-Openid")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ret":  0,
			"code": 0,
			"user_info": map[string]any{
				"access_token":  "NEW_" + openID,
				"refresh_token": "REF_" + openID,
				"openid":        openID,
			},
		})
	}))
	defer srv.Close()

	client := &Client{HTTP: srv.Client(), Endpoint: srv.URL}
	s1 := account.Session{SDKToken: "OLD1", Pairs: map[string]string{"openid": "owA", "refreshtoken": "R1"}}
	s2 := account.Session{SDKToken: "OLD2", Pairs: map[string]string{"openid": "owB", "refreshtoken": "R2"}}
	if err := client.refreshAndApply(context.Background(), &s1); err != nil {
		t.Fatal(err)
	}
	if err := client.refreshAndApply(context.Background(), &s2); err != nil {
		t.Fatal(err)
	}
	if s1.SDKToken != "NEW_owA" || s2.SDKToken != "NEW_owB" {
		t.Fatalf("unexpected tokens: s1=%q s2=%q", s1.SDKToken, s2.SDKToken)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 distinct upstream calls, got %d", got)
	}
}
