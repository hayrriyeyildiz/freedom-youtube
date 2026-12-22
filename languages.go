package main

// The languages a source can show titles in. YouTube's pages are asked for in one language (hl), and
// show each title in it when the channel, or YouTube itself, has translated it; otherwise as the
// channel wrote it. A downloaded file is named after the title as listed (download.go, fileTitle),
// so it is in the same language as its row.

// defaultLanguage is what a source shows when nothing else is chosen, and what a source saved
// before the option existed keeps showing.
const defaultLanguage = "en"

var languages = []choice{
	{"en", "English"},
	{"ar", "العربية (Arabic)"},
	{"cs", "Čeština (Czech)"},
	{"de", "Deutsch (German)"},
	{"es", "Español (Spanish)"},
	{"fr", "Français (French)"},
	{"hi", "हिन्दी (Hindi)"},
	{"id", "Bahasa Indonesia (Indonesian)"},
	{"it", "Italiano (Italian)"},
	{"ja", "日本語 (Japanese)"},
	{"ko", "한국어 (Korean)"},
	{"nl", "Nederlands (Dutch)"},
	{"pl", "Polski (Polish)"},
	{"pt", "Português (Portuguese)"},
	{"ru", "Русский (Russian)"},
	{"sv", "Svenska (Swedish)"},
	{"tr", "Türkçe (Turkish)"},
	{"uk", "Українська (Ukrainian)"},
	{"vi", "Tiếng Việt (Vietnamese)"},
	{"zh-CN", "中文 简体 (Chinese, Simplified)"},
	{"zh-TW", "中文 繁體 (Chinese, Traditional)"},
}

func languageChoices() []choice { return languages }

func isLanguage(code string) bool {
	for _, l := range languages {
		if l.Value == code {
			return true
		}
	}
	return false
}
