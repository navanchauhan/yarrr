package nfo

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
)

type UniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type SetBlock struct {
	Name string `xml:"name"`
}

type MovieNFO struct {
	XMLName   xml.Name   `xml:"movie"`
	Title     string     `xml:"title"`
	Year      int        `xml:"year,omitempty"`
	Plot      string     `xml:"plot,omitempty"`
	Runtime   int        `xml:"runtime,omitempty"`
	Set       *SetBlock  `xml:"set,omitempty"`
	UniqueIDs []UniqueID `xml:"uniqueid"`
}

type TVShowNFO struct {
	XMLName   xml.Name   `xml:"tvshow"`
	Title     string     `xml:"title"`
	Year      int        `xml:"year,omitempty"`
	Plot      string     `xml:"plot,omitempty"`
	UniqueIDs []UniqueID `xml:"uniqueid"`
}

type EpisodeNFO struct {
	XMLName   xml.Name   `xml:"episodedetails"`
	Title     string     `xml:"title"`
	Season    int        `xml:"season"`
	Episode   int        `xml:"episode"`
	Aired     string     `xml:"aired,omitempty"`
	Plot      string     `xml:"plot,omitempty"`
	UniqueIDs []UniqueID `xml:"uniqueid"`
}

func writeAtomicXML(targetPath string, doc any) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return err
	}
	raw, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	payload := append([]byte(xml.Header), raw...)
	payload = append(payload, '\n')

	tmp := targetPath + ".tmp"
	if err := os.WriteFile(tmp, payload, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, targetPath)
}

func WriteMovieNFO(path string, m MovieNFO) error {
	if m.Title == "" {
		return fmt.Errorf("movie NFO title required")
	}
	return writeAtomicXML(path, m)
}

func WriteTVShowNFO(path string, s TVShowNFO) error {
	if s.Title == "" {
		return fmt.Errorf("tvshow NFO title required")
	}
	return writeAtomicXML(path, s)
}

func WriteEpisodeNFO(path string, e EpisodeNFO) error {
	if e.Title == "" {
		return fmt.Errorf("episode NFO title required")
	}
	return writeAtomicXML(path, e)
}
