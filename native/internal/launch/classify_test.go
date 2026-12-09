package launch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"wmpfworkbench/internal/account"
)

func testClassifyClient(body string) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, body)
	}))
	client := New(nil)
	client.Endpoint = srv.URL
	client.Session = func(context.Context) (account.Session, error) {
		return account.Session{Pairs: map[string]string{"guid": "guid"}}, nil
	}
	return client
}

func TestClassifyAppUnlisted(t *testing.T) {
	client := testClassifyClient(`{"code":0,"data":{"apps":{}},"msg":""}`)
	got, err := client.ClassifyApp(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Listed || got.State != "unlisted" {
		t.Fatalf("listing=%+v", got)
	}
}

func TestClassifyAppStatusOrTypeUnsupportedIsUnlisted(t *testing.T) {
	body := `{"code":0,"data":{"apps":{"` + testID + `":{"pkg_name":"` + testID + `","app_name":"灰度目标","status":0,"game_type":2}}},"msg":""}`
	got, err := testClassifyClient(body).ClassifyApp(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Listed || got.State != "unlisted" {
		t.Fatalf("listing=%+v", got)
	}
	if got.Reason == "" {
		t.Fatal("unlisted reason must be retained")
	}
}

func TestClassifyAppListed(t *testing.T) {
	body := `{"code":0,"data":{"apps":{"` + testID + `":{"pkg_name":"` + testID + `","app_name":"茶颜悦色","status":1,"game_type":3}}},"msg":""}`
	client := testClassifyClient(body)
	got, err := client.ClassifyApp(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Listed || got.State != "listed" || got.AppName != "茶颜悦色" || got.GameType != 3 {
		t.Fatalf("listing=%+v", got)
	}
}

func TestClassifyAppSingleflightAndMintCacheReuse(t *testing.T) {
	var detailCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/pc_yyb_client/pcyyb_get_app_detail":
			detailCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			_, _ = io.WriteString(w, `{"code":0,"data":{"apps":{"`+testID+`":{"pkg_name":"`+testID+`","app_name":"并发缓存测试","status":1,"game_type":3}}},"msg":""}`)
		case "/v3/pcyyb_encrypt_wx_mini_program_launch_param":
			_, _ = io.WriteString(w, `{"code":0,"encrypt_param":{"iv":"iv1","data":"data1","timestamp":"1700000000","authtag":"tag1"}}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	client := New(nil)
	client.Endpoint = srv.URL
	client.Session = func(context.Context) (account.Session, error) {
		return account.Session{
			Pairs:    map[string]string{"guid": "guid", "openid": "oid"},
			SDKScope: "snsapi_runtime_pcsdk",
		}, nil
	}

	// 4 concurrent ClassifyApp calls must coalesce into 1 upstream HTTP call.
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got, err := client.ClassifyApp(context.Background(), testID)
			if err != nil {
				errs[idx] = err
				return
			}
			if !got.Listed || got.State != "listed" {
				t.Errorf("unexpected listing %+v", got)
			}
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d failed: %v", i, err)
		}
	}
	if got := detailCalls.Load(); got != 1 {
		t.Fatalf("expected 1 singleflight detail call, got %d", got)
	}

	// MintLaunch must reuse the cached listing without hitting pcyyb_get_app_detail again.
	dest := filepath.Join(t.TempDir(), "inputs")
	if _, err := client.MintLaunch(context.Background(), testID, "", dest); err != nil {
		t.Fatalf("MintLaunch failed: %v", err)
	}
	if got := detailCalls.Load(); got != 1 {
		t.Fatalf("expected MintLaunch to reuse listing cache (still 1 call), got %d", got)
	}
}
