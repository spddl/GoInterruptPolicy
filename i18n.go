package main

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// User interface language: follows the Windows display language. Supported are English (source text),
// German, French, Spanish, Russian and Hindi; all other languages fall back to English.
// For testing, the language of the GUI can be forced with uiLangFlag (e.g. "--ui-lang=ru").
var uiLang = detectUILang()

// Internal switch for testing, only valid as the sole argument. Deliberately not a flag.*:
// it starts the GUI instead of the command line mode and should not appear in -help.
const uiLangFlag = "--ui-lang="

func detectUILang() string {
	if v := forcedUILang(os.Args[1:]); v != "" {
		return v
	}
	if inTest() {
		return "en"
	}
	if langs, err := windows.GetUserPreferredUILanguages(windows.MUI_LANGUAGE_NAME); err == nil {
		for _, l := range langs {
			if code := normalizeLang(l); translations[code] != nil {
				return code
			}
		}
	}
	return "en"
}

// forcedUILang returns the language set by uiLangFlag, "" if none is forced.
func forcedUILang(args []string) string {
	if len(args) == 1 {
		if v, ok := strings.CutPrefix(args[0], uiLangFlag); ok {
			return normalizeLang(v)
		}
	}
	return ""
}

// normalizeLang turns "de-DE" or "RU_ru" into the language code "de" or "ru".
func normalizeLang(tag string) string {
	tag = strings.ToLower(tag)
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return tag
}

// translations: language code -> (English text -> translation).
var translations = map[string]map[string]string{
	"de": translationsDE,
	"ru": translationsRU,
	"hi": translationsHI,
	"fr": translationsFR,
	"es": translationsES,
}

// T translates an English user interface text into the current language.
// If the translation is missing, the English text is used.
func T(s string) string {
	if m := translations[uiLang]; m != nil {
		if t, ok := m[s]; ok {
			return t
		}
	}
	return s
}
