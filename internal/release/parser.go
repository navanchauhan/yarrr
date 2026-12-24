package release

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var (
	reSeasonEp   = regexp.MustCompile(`(?i)\bS(\d{1,2})E(\d{1,2})\b`)
	reAltEp      = regexp.MustCompile(`(?i)\b(\d{1,2})x(\d{2})\b`)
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
	clean := reNonAlnum.ReplaceAllString(strings.ToLower(s), " ")
	return strings.Fields(clean)
}

// TitleMatches verifies that the release title begins with the target title tokens
// (preventing false positives like "Vida.the.Vet.S01E05.Juno..." matching movie "Juno").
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
	return true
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
