package usenet

import (
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
)

type YEncPart struct {
	Name   string
	Begin  int64
	End    int64
	Size   int64
	CRC32  uint32
	HasCRC bool
	Data   []byte
}

// EncodeYEnc encodes payload into a valid yEnc frame (used by local NNTP twin & tests).
func EncodeYEnc(name string, payload []byte) []byte {
	var buf bytes.Buffer
	crc := crc32.ChecksumIEEE(payload)
	fmt.Fprintf(&buf, "=ybegin line=128 size=%d name=%s\r\n", len(payload), name)
	col := 0
	for _, b := range payload {
		c := byte((int(b) + 42) % 256)
		if c == 0x00 || c == '\r' || c == '\n' || c == '=' || (col == 0 && c == '.') {
			buf.WriteByte('=')
			buf.WriteByte(byte((int(c) + 64) % 256))
			col += 2
		} else {
			buf.WriteByte(c)
			col++
		}
		if col >= 128 {
			buf.WriteString("\r\n")
			col = 0
		}
	}
	if col > 0 {
		buf.WriteString("\r\n")
	}
	fmt.Fprintf(&buf, "=yend size=%d crc32=%08x\r\n", len(payload), crc)
	return buf.Bytes()
}

// DecodeYEnc decodes a single-part or multi-part yEnc NNTP article body and validates CRC32 when present.
func DecodeYEnc(raw []byte) (*YEncPart, error) {
	lines := bytes.Split(raw, []byte("\n"))
	part := &YEncPart{}
	inBody := false
	var decoded bytes.Buffer

	for _, ln := range lines {
		ln = bytes.TrimSuffix(ln, []byte("\r"))
		if bytes.HasPrefix(ln, []byte("=ybegin ")) {
			inBody = true
			parseYEncHeader(string(ln[8:]), part)
			continue
		}
		if bytes.HasPrefix(ln, []byte("=ypart ")) {
			parseYEncPartHeader(string(ln[7:]), part)
			continue
		}
		if bytes.HasPrefix(ln, []byte("=yend ")) {
			parseYEncFooter(string(ln[6:]), part)
			inBody = false
			break
		}
		if !inBody {
			continue
		}
		for i := 0; i < len(ln); i++ {
			b := ln[i]
			if b == '=' && i+1 < len(ln) {
				i++
				b = byte((int(ln[i]) - 64 + 256) % 256)
			}
			decoded.WriteByte(byte((int(b) - 42 + 256) % 256))
		}
	}

	if part.Name == "" {
		return nil, errors.New("missing =ybegin header")
	}
	part.Data = decoded.Bytes()
	if part.HasCRC {
		got := crc32.ChecksumIEEE(part.Data)
		if got != part.CRC32 {
			return nil, fmt.Errorf("yenc crc32 mismatch: got %08x want %08x", got, part.CRC32)
		}
	}
	return part, nil
}

func parseYEncHeader(s string, p *YEncPart) {
	if idx := strings.Index(s, "name="); idx >= 0 {
		p.Name = strings.TrimSpace(s[idx+5:])
		s = s[:idx]
	}
	for _, tok := range strings.Fields(s) {
		kv := strings.SplitN(tok, "=", 2)
		if len(kv) != 2 {
			continue
		}
		if kv[0] == "size" {
			p.Size, _ = strconv.ParseInt(kv[1], 10, 64)
		}
	}
}

func parseYEncPartHeader(s string, p *YEncPart) {
	for _, tok := range strings.Fields(s) {
		kv := strings.SplitN(tok, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "begin":
			p.Begin, _ = strconv.ParseInt(kv[1], 10, 64)
		case "end":
			p.End, _ = strconv.ParseInt(kv[1], 10, 64)
		}
	}
}

func parseYEncFooter(s string, p *YEncPart) {
	for _, tok := range strings.Fields(s) {
		kv := strings.SplitN(tok, "=", 2)
		if len(kv) != 2 {
			continue
		}
		if kv[0] == "crc32" || kv[0] == "pcrc32" {
			if v, err := strconv.ParseUint(kv[1], 16, 32); err == nil {
				p.CRC32 = uint32(v)
				p.HasCRC = true
			}
		}
	}
}
