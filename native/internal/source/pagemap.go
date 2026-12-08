package source

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// PageEntry summarizes one mini-program page extracted statically from unpacked
// wxapkg source (L1 runtime decrypt or L2 full export).
type PageEntry struct {
	Route      string   `json:"route"`
	Handlers   []string `json:"handlers,omitempty"`
	OpenTypes  []string `json:"open_types,omitempty"`
	APIs       []string `json:"apis,omitempty"`
	CloudFuncs []string `json:"cloud_functions,omitempty"`
}

var (
	reWXMLBind     = regexp.MustCompile(`\b(?:bind|catch):?(?:tap|submit|input|change|confirm)=["']([A-Za-z0-9_$]+)["']`)
	reWXMLOpenType = regexp.MustCompile(`\bopen-type=["']([A-Za-z0-9_-]+)["']`)
	reJSURLPath    = regexp.MustCompile(`["'](https?://[^"'\\\s]{6,160}|/[a-zA-Z0-9_.-]+/[a-zA-Z0-9_./-]{2,120})["']`)
	reJSCloudName  = regexp.MustCompile(`callFunction\s*\(\s*\{[^}]{0,120}?name\s*:\s*["']([^"']+)["']`)
)

func uniqueSorted(items []string, capN int) []string {
	if len(items) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	if capN > 0 && len(out) > capN {
		out = out[:capN]
	}
	return out
}

// BuildPageMap parses app.json + per-page .wxml/.js files under unpackedDir to
// give agents a compact static "route -> handlers -> APIs" navigation map.
func BuildPageMap(unpackedDir string, limit int) ([]PageEntry, error) {
	if strings.TrimSpace(unpackedDir) == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 80
	}
	rawCfg, err := os.ReadFile(filepath.Join(unpackedDir, "app.json"))
	if err != nil {
		return nil, err
	}
	var cfg struct {
		Pages       []string `json:"pages"`
		SubPackages []struct {
			Root  string   `json:"root"`
			Pages []string `json:"pages"`
		} `json:"subPackages"`
		Subpackages []struct {
			Root  string   `json:"root"`
			Pages []string `json:"pages"`
		} `json:"subpackages"`
	}
	if err := json.Unmarshal(rawCfg, &cfg); err != nil {
		return nil, err
	}
	routes := append([]string(nil), cfg.Pages...)
	for _, sp := range append(cfg.SubPackages, cfg.Subpackages...) {
		root := strings.Trim(sp.Root, "/")
		for _, p := range sp.Pages {
			p = strings.TrimLeft(p, "/")
			if root != "" {
				routes = append(routes, root+"/"+p)
			} else {
				routes = append(routes, p)
			}
		}
	}
	routes = uniqueSorted(routes, limit)
	out := make([]PageEntry, 0, len(routes))
	for _, route := range routes {
		clean := filepath.FromSlash(strings.TrimLeft(route, "/"))
		entry := PageEntry{Route: route}
		if wxml, err := os.ReadFile(filepath.Join(unpackedDir, clean+".wxml")); err == nil {
			text := string(wxml)
			var hs, ots []string
			for _, m := range reWXMLBind.FindAllStringSubmatch(text, 40) {
				hs = append(hs, m[1])
			}
			for _, m := range reWXMLOpenType.FindAllStringSubmatch(text, 10) {
				ots = append(ots, m[1])
			}
			entry.Handlers = uniqueSorted(hs, 20)
			entry.OpenTypes = uniqueSorted(ots, 8)
		}
		if js, err := os.ReadFile(filepath.Join(unpackedDir, clean+".js")); err == nil {
			text := string(js)
			var apis, clouds []string
			for _, m := range reJSURLPath.FindAllStringSubmatch(text, 40) {
				u := m[1]
				if strings.HasSuffix(u, ".png") || strings.HasSuffix(u, ".jpg") || strings.HasSuffix(u, ".svg") {
					continue
				}
				apis = append(apis, u)
			}
			for _, m := range reJSCloudName.FindAllStringSubmatch(text, 15) {
				clouds = append(clouds, m[1])
			}
			entry.APIs = uniqueSorted(apis, 20)
			entry.CloudFuncs = uniqueSorted(clouds, 10)
		}
		out = append(out, entry)
	}
	return out, nil
}
