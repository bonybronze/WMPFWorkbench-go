package source

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBuildPageMapExtractsRoutesHandlersAndAPIs(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("app.json", `{"pages":["pages/index/index"],"subPackages":[{"root":"pkgA","pages":["order/detail"]}]}`)
	mustWrite("pages/index/index.wxml", `<view bindtap="onSearch"><button open-type="getPhoneNumber" bindgetphonenumber="onPhone">登录</button></view>`)
	mustWrite("pages/index/index.js", `wx.request({url:"https://api.demo.test/v1/home"}); wx.cloud.callFunction({name:"getHomeData"});`)
	mustWrite("pkgA/order/detail.wxml", `<button catch:tap="submitOrder">提交</button>`)
	mustWrite("pkgA/order/detail.js", `const ep = "/api/v2/order/submit";`)

	entries, err := BuildPageMap(dir, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 pages, got %+v", entries)
	}
	byRoute := map[string]PageEntry{}
	for _, e := range entries {
		byRoute[e.Route] = e
	}
	idx := byRoute["pages/index/index"]
	if len(idx.Handlers) != 1 || idx.Handlers[0] != "onSearch" || len(idx.OpenTypes) != 1 || idx.OpenTypes[0] != "getPhoneNumber" {
		t.Fatalf("unexpected index wxml extraction: %+v", idx)
	}
	if len(idx.APIs) != 1 || idx.APIs[0] != "https://api.demo.test/v1/home" || len(idx.CloudFuncs) != 1 || idx.CloudFuncs[0] != "getHomeData" {
		t.Fatalf("unexpected index js extraction: %+v", idx)
	}
	ord := byRoute["pkgA/order/detail"]
	if len(ord.Handlers) != 1 || ord.Handlers[0] != "submitOrder" || len(ord.APIs) != 1 || ord.APIs[0] != "/api/v2/order/submit" {
		t.Fatalf("unexpected subpackage extraction: %+v", ord)
	}
}
