// Package langmap turns the providers' language codes into one display label.
//
// Providers disagree on spelling: DramaBox returns "GERMAN"/"de", DramaWave
// returns "zh-CN"/"en-US", ReelShort only says English. The catalogue needs one
// field the UI can facet on, so everything is normalised to an English language
// name plus the original code.
package langmap

import "strings"

var names = map[string]string{
	"en": "English", "de": "German", "fr": "French", "es": "Spanish",
	"pt": "Portuguese", "it": "Italian", "nl": "Dutch", "pl": "Polish",
	"id": "Indonesian", "in": "Indonesian", "ms": "Malay", "vi": "Vietnamese", "th": "Thai",
	"tl": "Filipino", "fil": "Filipino", "zh": "Chinese",
	"zhhans": "Chinese (Simplified)", "zh-hans": "Chinese (Simplified)",
	"zhhant": "Chinese (Traditional)", "zh-hant": "Chinese (Traditional)",
	"ja": "Japanese",
	"ko": "Korean", "ru": "Russian", "uk": "Ukrainian", "tr": "Turkish",
	"ar": "Arabic", "hi": "Hindi", "ta": "Tamil", "te": "Telugu",
	"bn": "Bengali", "ur": "Urdu", "fa": "Persian", "he": "Hebrew", "iw": "Hebrew",
	"sv": "Swedish", "da": "Danish", "nb": "Norwegian", "fi": "Finnish",
	"cs": "Czech", "sk": "Slovak", "hu": "Hungarian", "ro": "Romanian",
	"bg": "Bulgarian", "el": "Greek", "hr": "Croatian", "sr": "Serbian",
	"sl": "Slovenian", "lt": "Lithuanian", "lv": "Latvian", "et": "Estonian",
	"sw": "Swahili", "af": "Afrikaans", "ca": "Catalan", "eu": "Basque",
	"my": "Burmese", "km": "Khmer", "lo": "Lao", "ne": "Nepali",
}

var longNames = map[string]string{
	"english": "English", "german": "German", "spanish": "Spanish",
	"portuguese": "Portuguese", "french": "French", "italian": "Italian",
	"dutch": "Dutch", "polish": "Polish", "bahasa_indonesia": "Indonesian",
	"bahasa_melayu": "Malay", "vietnamese": "Vietnamese", "thai": "Thai",
	"chinese": "Chinese", "japanese": "Japanese", "korean": "Korean",
	"russian": "Russian", "turkish": "Turkish", "arabic": "Arabic",
	"hindi": "Hindi", "filipino": "Filipino", "swedish": "Swedish",
}

// Name maps an ISO-ish code ("de", "zh-CN", "en-US") or an already-spelled name
// ("GERMAN") to a display label. Unknown input is returned unchanged rather
// than guessed.
func Name(code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	lower := strings.ToLower(code)
	if name, ok := longNames[lower]; ok {
		return name
	}
	if name, ok := names[lower]; ok {
		return name
	}
	base := lower
	if i := strings.IndexAny(base, "-_"); i > 0 {
		base = base[:i]
	}
	if name, ok := names[base]; ok {
		return name
	}
	// Already a display name ("GERMAN") or an unknown code: keep it verbatim so
	// the UI never invents a language.
	return code
}
