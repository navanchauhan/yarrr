package release

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	reSeasonEp   = regexp.MustCompile(`(?i)\bS(\d{1,2})[._-]?E(\d{1,3})\b`)
	reAltEp      = regexp.MustCompile(`(?i)\b(\d{1,2})x(\d{2,3})\b`)
	reSeasonOnly = regexp.MustCompile(`(?i)\b(?:S\d{1,2}\b|Season[\s._-]*\d{1,2}\b|Complete[\s._-]*Series\b)`)
	reYear       = regexp.MustCompile(`\b(19\d{2}|20\d{2})\b`)
	reNonAlnum   = regexp.MustCompile(`[^a-z0-9]+`)
)

type Parsed struct {
	Resolution  string
	Quality     string
	Season      int
	Episode     int
	Year        int
	IsTVRelease bool
}

func ParseTitle(title string) Parsed {
	low := strings.ToLower(title)
	p := Parsed{
		Resolution: "unknown",
		Quality:    "unknown",
	}

	switch {
	case strings.Contains(low, "2160p") || strings.Contains(low, "4k") || strings.Contains(low, "uhd"):
		p.Resolution = "2160p"
	case strings.Contains(low, "1080p"):
		p.Resolution = "1080p"
	case strings.Contains(low, "720p"):
		p.Resolution = "720p"
	}

	switch {
	case strings.Contains(low, "remux") && p.Resolution == "1080p":
		p.Quality = "Remux-1080p"
	case (strings.Contains(low, "bluray") || strings.Contains(low, "blu-ray") || strings.Contains(low, "bdrip")) && p.Resolution == "2160p":
		p.Quality = "Bluray-2160p"
	case (strings.Contains(low, "bluray") || strings.Contains(low, "blu-ray") || strings.Contains(low, "bdrip")) && p.Resolution == "1080p":
		p.Quality = "Bluray-1080p"
	case (strings.Contains(low, "bluray") || strings.Contains(low, "blu-ray")) && p.Resolution == "720p":
		p.Quality = "Bluray-720p"
	case (strings.Contains(low, "web-dl") || strings.Contains(low, "webdl")) && p.Resolution == "2160p":
		p.Quality = "WEBDL-2160p"
	case (strings.Contains(low, "web-dl") || strings.Contains(low, "webdl")) && p.Resolution == "1080p":
		p.Quality = "WEBDL-1080p"
	case (strings.Contains(low, "web-dl") || strings.Contains(low, "webdl")) && p.Resolution == "720p":
		p.Quality = "WEBDL-720p"
	case strings.Contains(low, "webrip") && p.Resolution == "1080p":
		p.Quality = "WEBRip-1080p"
	case strings.Contains(low, "hdtv") && p.Resolution == "1080p":
		p.Quality = "HDTV-1080p"
	case strings.Contains(low, "hdtv") && p.Resolution == "720p":
		p.Quality = "HDTV-720p"
	case p.Resolution == "1080p":
		p.Quality = "WEBDL-1080p"
	case p.Resolution == "2160p":
		p.Quality = "WEBDL-2160p"
	}

	if m := reSeasonEp.FindStringSubmatch(title); len(m) == 3 {
		p.Season, _ = strconv.Atoi(m[1])
		p.Episode, _ = strconv.Atoi(m[2])
		p.IsTVRelease = true
	} else if m := reAltEp.FindStringSubmatch(title); len(m) == 3 {
		p.Season, _ = strconv.Atoi(m[1])
		p.Episode, _ = strconv.Atoi(m[2])
		p.IsTVRelease = true
	} else if reSeasonOnly.MatchString(title) {
		p.IsTVRelease = true
	}
	if m := reYear.FindStringSubmatch(title); len(m) == 2 {
		p.Year, _ = strconv.Atoi(m[1])
	}
	return p
}

func tokenizeNormalized(s string) []string {
	// ADV-18: Strip apostrophes before splitting so "Philosopher's" == "Philosophers".
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "\u2019", "")
	clean := reNonAlnum.ReplaceAllString(strings.ToLower(s), " ")
	return strings.Fields(clean)
}

var (
	reSeasonTok  = regexp.MustCompile(`^s\d{1,2}(?:e\d{1,2})?$`)
	reAltEpTok   = regexp.MustCompile(`^\d{1,2}x\d{2}$`)
	reYearTok    = regexp.MustCompile(`^(?:19\d{2}|20\d{2})$`)
	boundaryToks = map[string]bool{
		"2160p": true, "1080p": true, "720p": true, "480p": true, "4k": true, "uhd": true,
		"bluray": true, "blu": true, "bdrip": true, "brrip": true, "web": true, "webdl": true,
		"webrip": true, "hdtv": true, "remux": true, "dvdrip": true, "hdrip": true,
		"extended": true, "unrated": true, "directors": true, "director": true, "theatrical": true,
		"imax": true, "remastered": true, "proper": true, "repack": true, "internal": true,
		"complete": true, "season": true, "multi": true, "dual": true, "x264": true, "x265": true,
		"h264": true, "h265": true, "hevc": true, "av1": true, "hdr": true, "hdr10": true, "dv": true,
	}
	countryBoundaryToks = map[string]bool{"us": true, "uk": true, "au": true, "ca": true, "jp": true}
)

func isTitleBoundaryToken(tok string) bool {
	return reYearTok.MatchString(tok) || reSeasonTok.MatchString(tok) || reAltEpTok.MatchString(tok) || boundaryToks[tok]
}

// TitleMatches verifies that the release title matches the target title cleanly up to a
// metadata boundary (year, SxxExx, resolution, source/edition), preventing both prefix
// noise ("Vida.the.Vet.S01E05.Juno") and spin-off/sequel collisions ("Harry Potter Wizards
// of Baking S01E01" matching "Harry Potter", or "Dune Part Two" matching "Dune").
func TitleMatches(targetTitle, releaseTitle string) bool {
	want := tokenizeNormalized(targetTitle)
	if len(want) == 0 {
		return true
	}
	got := tokenizeNormalized(releaseTitle)
	if len(got) < len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	if len(got) == len(want) {
		return true
	}
	nextIdx := len(want)
	next := got[nextIdx]
	if countryBoundaryToks[next] {
		if nextIdx+1 >= len(got) {
			return true
		}
		return isTitleBoundaryToken(got[nextIdx+1])
	}
	if reYearTok.MatchString(next) {
		// Reject "Harry Potter 2024 Wizards..." if non-boundary title words follow year before SxxExx.
		if nextIdx+1 < len(got) && !isTitleBoundaryToken(got[nextIdx+1]) {
			// Allow common release-group/distributor words only if not a TV release with extra title words before SxxExx
			for k := nextIdx + 1; k < len(got); k++ {
				if reSeasonTok.MatchString(got[k]) || reAltEpTok.MatchString(got[k]) {
					return false
				}
			}
		}
		return true
	}
	return isTitleBoundaryToken(next)
}

// TitleMatchesAny returns true when releaseTitle matches the primary title or any official alias (ADV-18).
func TitleMatchesAny(titles []string, releaseTitle string) bool {
	hasAny := false
	for _, t := range titles {
		if strings.TrimSpace(t) == "" {
			continue
		}
		hasAny = true
		if TitleMatches(t, releaseTitle) {
			return true
		}
	}
	return !hasAny
}

var defaultPoisonExts = []string{".exe", ".bat", ".cmd", ".scr", ".msi", ".lnk", ".vbs", ".ps1", ".sh", ".com", ".pif"}
var mediaExts = map[string]bool{".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".m4v": true, ".ts": true}

// CheckPoison detects executables, fake/double extensions (e.g. movie.mkv.exe), and password-protected archives on sight.
func CheckPoison(files []string, passwordProtected bool, poisonExts []string) (bool, string) {
	if passwordProtected {
		return true, "password_protected"
	}
	exts := poisonExts
	if len(exts) == 0 {
		exts = defaultPoisonExts
	}
	extSet := make(map[string]bool, len(exts))
	for _, e := range exts {
		extSet[strings.ToLower(e)] = true
	}
	for _, f := range files {
		base := strings.ToLower(filepath.Base(strings.TrimSpace(f)))
		if base == "" {
			continue
		}
		ext := filepath.Ext(base)
		if extSet[ext] {
			stem := strings.TrimSuffix(base, ext)
			if mediaExts[filepath.Ext(stem)] {
				return true, "fake_extension"
			}
			return true, "poison_file"
		}
	}
	return false, ""
}

var foreignTokenLang = map[string]string{
	"castellano": "es", "espanol": "es", "spanish": "es", "temporada": "es", "latam": "es", "latino": "es", "subesp": "es",
	"german": "de", "deutsch": "de",
	"french": "fr", "truefrench": "fr", "vostfr": "fr", "subfr": "fr",
	"italian": "it", "italiano": "it", "subita": "it",
	"russian": "ru",
	"ukrainian": "uk",
	"japanese": "ja", "jap": "ja",
	"korean": "ko",
	"polish": "pl",
	"turkish": "tr",
	"portuguese": "pt", "dublado": "pt",
	"dutch": "nl",
	"swedish": "sv",
	"danish": "da",
	"norwegian": "no",
	"finnish": "fi",
	"czech": "cs",
	"hungarian": "hu",
	"hindi": "hi",
	"chinese": "zh", "mandarin": "zh", "cantonese": "zh",
}

var isoLangAliases = map[string]string{
	"en": "en", "eng": "en", "english": "en",
	"es": "es", "spa": "es", "spanish": "es",
	"de": "de", "deu": "de", "ger": "de", "german": "de",
	"fr": "fr", "fra": "fr", "fre": "fr", "french": "fr",
	"it": "it", "ita": "it", "italian": "it",
	"ru": "ru", "rus": "ru", "russian": "ru",
	"uk": "uk", "ukr": "uk", "ukrainian": "uk",
	"ja": "ja", "jpn": "ja", "japanese": "ja",
	"ko": "ko", "kor": "ko", "korean": "ko",
	"pl": "pl", "pol": "pl", "polish": "pl",
	"tr": "tr", "tur": "tr", "turkish": "tr",
	"pt": "pt", "por": "pt", "portuguese": "pt",
	"nl": "nl", "nld": "nl", "dut": "nl", "dutch": "nl",
	"sv": "sv", "swe": "sv", "swedish": "sv",
	"da": "da", "dan": "da", "danish": "da",
	"no": "no", "nor": "no", "norwegian": "no",
	"fi": "fi", "fin": "fi", "finnish": "fi",
	"cs": "cs", "ces": "cs", "cze": "cs", "czech": "cs",
	"hu": "hu", "hun": "hu", "hungarian": "hu",
	"hi": "hi", "hin": "hi", "hindi": "hi",
	"zh": "zh", "zho": "zh", "chi": "zh", "chinese": "zh",
}

func normalizeISOLang(lang string) string {
	k := strings.ToLower(strings.TrimSpace(lang))
	if v, ok := isoLangAliases[k]; ok {
		return v
	}
	return k
}

var englishAudioTokens = map[string]bool{
	"eng": true, "english": true, "multi": true, "dual": true,
}

// IsForeignOnlyRelease enforces RULING-09 / ADV-21:
// - Releases tagged Multi/Dual/English are always allowed.
// - Releases explicitly tagged with a foreign language are allowed ONLY if that language
//   matches the title's native original_language (so international titles keep native audio
//   + English subtitles); third-party dubs and foreign dubs on English originals are rejected.
func IsForeignOnlyRelease(releaseTitle, targetTitle, originalLanguage string) bool {
	targetSet := map[string]bool{}
	for _, t := range tokenizeNormalized(targetTitle) {
		targetSet[t] = true
	}
	nativeLang := normalizeISOLang(originalLanguage)
	if nativeLang == "" {
		nativeLang = "en"
	}
	hasUnwantedForeign := false
	for _, tok := range tokenizeNormalized(releaseTitle) {
		if englishAudioTokens[tok] {
			return false
		}
		if lang, ok := foreignTokenLang[tok]; ok && !targetSet[tok] {
			if lang != nativeLang {
				hasUnwantedForeign = true
			}
		}
	}
	return hasUnwantedForeign
}
