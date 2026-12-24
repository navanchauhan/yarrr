package usenet

import (
	"encoding/xml"
	"fmt"
	"io"
	"sort"
	"strings"
)

type NZB struct {
	XMLName xml.Name  `xml:"nzb"`
	Files   []NZBFile `xml:"file"`
}

type NZBFile struct {
	Poster   string       `xml:"poster,attr"`
	Subject  string       `xml:"subject,attr"`
	Groups   []string     `xml:"groups>group"`
	Segments []NZBSegment `xml:"segments>segment"`
}

type NZBSegment struct {
	Bytes     int64  `xml:"bytes,attr"`
	Number    int    `xml:"number,attr"`
	MessageID string `xml:",chardata"`
}

func ParseNZB(r io.Reader) (*NZB, error) {
	var doc NZB
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse nzb: %w", err)
	}
	if len(doc.Files) == 0 {
		return nil, fmt.Errorf("nzb contains no files")
	}
	for i := range doc.Files {
		for j := range doc.Files[i].Segments {
			doc.Files[i].Segments[j].MessageID = strings.TrimSpace(doc.Files[i].Segments[j].MessageID)
		}
		sort.Slice(doc.Files[i].Segments, func(a, b int) bool {
			return doc.Files[i].Segments[a].Number < doc.Files[i].Segments[b].Number
		})
	}
	return &doc, nil
}
