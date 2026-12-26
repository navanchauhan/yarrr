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
	Name        string
	Part        int
	Total       int
	IsMultipart bool
	Begin       int64
	End         int64
	Size        int64
	CRC32       uint32
	HasCRC      bool
	PartCRC32   uint32
	HasPartCRC  bool
	FileCRC32   uint32
	HasFileCRC  bool
	Data        []byte
}

func encodeYEncBody(buf *bytes.Buffer, payload []byte) {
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
}

// EncodeYEnc encodes payload into a valid single-part yEnc frame (used by local NNTP twin & tests).
func EncodeYEnc(name string, payload []byte) []byte {
	var buf bytes.Buffer
	crc := crc32.ChecksumIEEE(payload)
	fmt.Fprintf(&buf, "=ybegin line=128 size=%d name=%s\r\n", len(payload), name)
	encodeYEncBody(&buf, payload)
	fmt.Fprintf(&buf, "=yend size=%d crc32=%08x\r\n", len(payload), crc)
	return buf.Bytes()
}

// EncodeYEncPart encodes a single segment of a multi-part yEnc file (with =ypart, pcrc32, and whole-file crc32 on the final part).
func EncodeYEncPart(name string, fullPayload []byte, partNum, totalParts int, begin1, end1 int64) []byte {
	var buf bytes.Buffer
	seg := fullPayload[begin1-1 : end1]
	pcrc := crc32.ChecksumIEEE(seg)
	fmt.Fprintf(&buf, "=ybegin part=%d total=%d line=128 size=%d name=%s\r\n", partNum, totalParts, len(fullPayload), name)
	fmt.Fprintf(&buf, "=ypart begin=%d end=%d\r\n", begin1, end1)
	encodeYEncBody(&buf, seg)
	if partNum == totalParts {
		fcrc := crc32.ChecksumIEEE(fullPayload)
		fmt.Fprintf(&buf, "=yend size=%d part=%d pcrc32=%08x crc32=%08x\r\n", len(seg), partNum, pcrc, fcrc)
	} else {
		fmt.Fprintf(&buf, "=yend size=%d part=%d pcrc32=%08x\r\n", len(seg), partNum, pcrc)
	}
	return buf.Bytes()
}

// DecodeYEnc decodes a single-part or multi-part yEnc NNTP article body and validates CRC32 when present.
func DecodeYEnc(raw []byte) (*YEncPart, error) {
	return DecodeYEncInto(raw, nil)
}

// DecodeYEncInto decodes a single-part or multi-part yEnc NNTP article body directly into dst
// (reusing its backing array when large enough) and scans lines in-place with zero intermediate
// slice allocations to minimize GC churn under high concurrent NNTP throughput.
func DecodeYEncInto(raw []byte, dst []byte) (*YEncPart, error) {
	part := &YEncPart{}
	inBody := false
	if cap(dst) < len(raw) {
		dst = make([]byte, 0, len(raw))
	} else {
		dst = dst[:0]
	}

	rem := raw
	for len(rem) > 0 {
		var ln []byte
		if idx := bytes.IndexByte(rem, '\n'); idx >= 0 {
			ln = rem[:idx]
			rem = rem[idx+1:]
		} else {
			ln = rem
			rem = nil
		}
		if len(ln) > 0 && ln[len(ln)-1] == '\r' {
			ln = ln[:len(ln)-1]
		}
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
			dst = append(dst, byte((int(b)-42+256)%256))
		}
	}

	if part.Name == "" {
		return nil, errors.New("missing =ybegin header")
	}
	part.Data = dst
	// ADV-14: On multi-part yEnc segments, pcrc32 validates this segment while crc32 on the
	// final part is the WHOLE-FILE CRC32 (never compare whole-file crc32 against a single segment).
	if part.HasPartCRC {
		got := crc32.ChecksumIEEE(part.Data)
		if got != part.PartCRC32 {
			return nil, fmt.Errorf("yenc pcrc32 mismatch: got %08x want %08x", got, part.PartCRC32)
		}
	} else if !part.IsMultipart && part.HasFileCRC {
		got := crc32.ChecksumIEEE(part.Data)
		if got != part.FileCRC32 {
			return nil, fmt.Errorf("yenc crc32 mismatch: got %08x want %08x", got, part.FileCRC32)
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
		switch kv[0] {
		case "size":
			p.Size, _ = strconv.ParseInt(kv[1], 10, 64)
		case "part":
			p.Part, _ = strconv.Atoi(kv[1])
			if p.Part > 0 {
				p.IsMultipart = true
			}
		case "total":
			p.Total, _ = strconv.Atoi(kv[1])
			if p.Total > 0 {
				p.IsMultipart = true
			}
		}
	}
}

func parseYEncPartHeader(s string, p *YEncPart) {
	p.IsMultipart = true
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
		switch kv[0] {
		case "pcrc32":
			if v, err := strconv.ParseUint(kv[1], 16, 32); err == nil {
				p.PartCRC32 = uint32(v)
				p.HasPartCRC = true
				p.CRC32 = uint32(v)
				p.HasCRC = true
			}
		case "crc32":
			if v, err := strconv.ParseUint(kv[1], 16, 32); err == nil {
				p.FileCRC32 = uint32(v)
				p.HasFileCRC = true
				if !p.HasPartCRC && !p.IsMultipart {
					p.CRC32 = uint32(v)
					p.HasCRC = true
				}
			}
		}
	}
}
