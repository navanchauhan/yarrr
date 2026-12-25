package domain

import (
	"encoding/json"
	"strings"
)

// ExtractAliases extracts official alternate titles persisted in MediaItem.MetadataJSON (ADV-18).
func ExtractAliases(metadataJSON string) []string {
	if strings.TrimSpace(metadataJSON) == "" {
		return nil
	}
	var doc struct {
		Aliases []string `json:"aliases"`
	}
	if err := json.Unmarshal([]byte(metadataJSON), &doc); err != nil {
		return nil
	}
	var out []string
	for _, a := range doc.Aliases {
		if a = strings.TrimSpace(a); len(a) >= 4 {
			out = append(out, a)
		}
	}
	return out
}

// ExtractOriginalLanguage extracts original_language / originalLanguage from MediaItem.MetadataJSON (RULING-09).
func ExtractOriginalLanguage(metadataJSON string) string {
	if strings.TrimSpace(metadataJSON) == "" {
		return ""
	}
	var doc struct {
		OriginalLanguage      string `json:"original_language"`
		OriginalLanguageCamel string `json:"originalLanguage"`
	}
	if err := json.Unmarshal([]byte(metadataJSON), &doc); err != nil {
		return ""
	}
	if s := strings.TrimSpace(doc.OriginalLanguage); s != "" {
		return strings.ToLower(s)
	}
	return strings.ToLower(strings.TrimSpace(doc.OriginalLanguageCamel))
}
