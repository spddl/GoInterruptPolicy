package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// uiKeys collects all user interface texts in the source: T("…") and detailLine("…", …) (details text of the tree view).
func uiKeys(t *testing.T) []string {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || strings.HasPrefix(f, "i18n") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok || (id.Name != "T" && id.Name != "detailLine" && id.Name != "list") {
				return true
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil {
					seen[s] = true
				}
			}
			return true
		})
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestI18nComplete(t *testing.T) {
	keys := uiKeys(t)
	if len(keys) == 0 {
		t.Fatal("no UI strings found")
	}
	for lang, m := range translations {
		for _, k := range keys {
			if m[k] == "" {
				t.Errorf("%s: missing translation for %q", lang, k)
			}
		}
		for k := range m {
			if !contains(keys, k) {
				t.Errorf("%s: unused translation %q", lang, k)
			}
		}
	}
}

func TestI18nPlaceholders(t *testing.T) {
	for lang, m := range translations {
		for k, v := range m {
			for _, verb := range []string{"%d", "%s", "%%"} {
				if strings.Count(k, verb) != strings.Count(v, verb) {
					t.Errorf("%s: placeholder %s differs in %q -> %q", lang, verb, k, v)
				}
			}
			if lang != "hi" && strings.Count(k, "&") != strings.Count(v, "&") && strings.Contains(k, "&") {
				t.Errorf("%s: menu accelerator missing in %q -> %q", lang, k, v)
			}
		}
	}
}

func TestI18nFallbackAndLang(t *testing.T) {
	if got := normalizeLang("de-DE"); got != "de" {
		t.Errorf("normalizeLang = %q", got)
	}
	old := uiLang
	defer func() { uiLang = old }()
	uiLang = "xx"
	if T("Close") != "Close" {
		t.Error("unknown language must fall back to English")
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func TestListUIKeys(t *testing.T) {
	if os.Getenv("LIST_UI_KEYS") == "" {
		t.Skip()
	}
	for _, k := range uiKeys(t) {
		t.Logf("%q", k)
	}
}

func TestForcedUILang(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"nothing forced", nil, ""},
		{"language", []string{uiLangFlag + "en"}, "en"},
		{"language with region", []string{uiLangFlag + "ru-RU"}, "ru"},
		{"empty value", []string{uiLangFlag}, ""},
		{"command line mode", []string{"-list"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := forcedUILang(tt.args); got != tt.want {
				t.Errorf("forcedUILang(%q) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}
