package langmap

import "testing"

func TestName(t *testing.T) {
	cases := map[string]string{
		"en":     "English",
		"en-US":  "English",
		"de":     "German",
		"zh-CN":  "Chinese",
		"zhHans": "Chinese (Simplified)",
		"zhHant": "Chinese (Traditional)",
		"pt-PT":  "Portuguese",
		"es-MX":  "Spanish",
		"ko-KR":  "Korean",
		"GERMAN": "German",
		"":       "",
		"xx-YY":  "xx-YY",
	}
	for in, want := range cases {
		if got := Name(in); got != want {
			t.Errorf("Name(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNameLegacyCodes(t *testing.T) {
	// ISO 639-1 legacy codes still appear in DramaBox's simpleLanguage field.
	for code, want := range map[string]string{
		"in": "Indonesian",
		"iw": "Hebrew",
	} {
		if got := Name(code); got != want {
			t.Errorf("Name(%q) = %q, want %q", code, got, want)
		}
	}
}
