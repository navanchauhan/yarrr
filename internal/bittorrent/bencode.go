package bittorrent

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// EncodeBencode encodes Go primitives (int64/int, string/[]byte, []any, map[string]any) to BEP-3 bencode.
func EncodeBencode(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := encodeBencodeTo(&buf, v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeBencodeTo(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case int:
		fmt.Fprintf(buf, "i%de", x)
	case int64:
		fmt.Fprintf(buf, "i%de", x)
	case string:
		fmt.Fprintf(buf, "%d:%s", len(x), x)
	case []byte:
		fmt.Fprintf(buf, "%d:", len(x))
		buf.Write(x)
	case []any:
		buf.WriteByte('l')
		for _, item := range x {
			if err := encodeBencodeTo(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	case map[string]any:
		buf.WriteByte('d')
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(buf, "%d:%s", len(k), k)
			if err := encodeBencodeTo(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
	default:
		return fmt.Errorf("unsupported bencode type %T", v)
	}
	return nil
}

func DecodeBencode(raw []byte) (any, error) {
	val, _, err := decodeAt(raw, 0)
	return val, err
}

func decodeAt(b []byte, pos int) (any, int, error) {
	if pos >= len(b) {
		return nil, pos, errors.New("unexpected end of bencode")
	}
	switch b[pos] {
	case 'i':
		end := bytes.IndexByte(b[pos:], 'e')
		if end < 0 {
			return nil, pos, errors.New("unterminated bencode int")
		}
		v, err := strconv.ParseInt(string(b[pos+1:pos+end]), 10, 64)
		return v, pos + end + 1, err
	case 'l':
		pos++
		var list []any
		for pos < len(b) && b[pos] != 'e' {
			item, next, err := decodeAt(b, pos)
			if err != nil {
				return nil, next, err
			}
			list = append(list, item)
			pos = next
		}
		if pos >= len(b) {
			return nil, pos, errors.New("unterminated bencode list")
		}
		return list, pos + 1, nil
	case 'd':
		pos++
		m := make(map[string]any)
		for pos < len(b) && b[pos] != 'e' {
			kRaw, next, err := decodeAt(b, pos)
			if err != nil {
				return nil, next, err
			}
			kBytes, ok := kRaw.([]byte)
			if !ok {
				return nil, next, errors.New("bencode dict key must be string")
			}
			v, next2, err := decodeAt(b, next)
			if err != nil {
				return nil, next2, err
			}
			m[string(kBytes)] = v
			pos = next2
		}
		if pos >= len(b) {
			return nil, pos, errors.New("unterminated bencode dict")
		}
		return m, pos + 1, nil
	default:
		colon := bytes.IndexByte(b[pos:], ':')
		if colon < 0 {
			return nil, pos, errors.New("invalid bencode string length")
		}
		n, err := strconv.Atoi(string(b[pos : pos+colon]))
		if err != nil || n < 0 {
			return nil, pos, errors.New("invalid bencode string length number")
		}
		start := pos + colon + 1
		if start+n > len(b) {
			return nil, pos, errors.New("truncated bencode string")
		}
		cp := make([]byte, n)
		copy(cp, b[start:start+n])
		return cp, start + n, nil
	}
}

type TorrentFileSpec struct {
	Index  int
	Path   string
	Offset int64
	Length int64
}

type MetaInfo struct {
	Announce    string
	Name        string
	InfoHash    [20]byte
	InfoHashHex string
	PieceLength int64
	Pieces      [][20]byte
	Files       []TorrentFileSpec
	TotalLength int64
}

// BuildMetaInfo creates a valid BEP-3 MetaInfo from in-memory file payloads (used in twins & tests).
func BuildMetaInfo(name, announce string, pieceLength int64, files []struct {
	RelPath string
	Data    []byte
}) (MetaInfo, error) {
	if pieceLength <= 0 {
		pieceLength = 16384
	}
	var stream bytes.Buffer
	var specs []TorrentFileSpec
	var infoFiles []any
	var offset int64

	for idx, f := range files {
		stream.Write(f.Data)
		specs = append(specs, TorrentFileSpec{
			Index:  idx,
			Path:   f.RelPath,
			Offset: offset,
			Length: int64(len(f.Data)),
		})
		parts := strings.Split(f.RelPath, "/")
		pAny := make([]any, len(parts))
		for i, p := range parts {
			pAny[i] = p
		}
		infoFiles = append(infoFiles, map[string]any{
			"length": int64(len(f.Data)),
			"path":   pAny,
		})
		offset += int64(len(f.Data))
	}

	raw := stream.Bytes()
	numPieces := (len(raw) + int(pieceLength) - 1) / int(pieceLength)
	pieces := make([][20]byte, numPieces)
	var concatPieces bytes.Buffer
	for p := 0; p < numPieces; p++ {
		start := p * int(pieceLength)
		end := start + int(pieceLength)
		if end > len(raw) {
			end = len(raw)
		}
		h := sha1.Sum(raw[start:end])
		pieces[p] = h
		concatPieces.Write(h[:])
	}

	infoDict := map[string]any{
		"name":         name,
		"piece length": pieceLength,
		"pieces":       concatPieces.Bytes(),
		"files":        infoFiles,
	}
	encodedInfo, err := EncodeBencode(infoDict)
	if err != nil {
		return MetaInfo{}, err
	}
	ih := sha1.Sum(encodedInfo)
	return MetaInfo{
		Announce:    announce,
		Name:        name,
		InfoHash:    ih,
		InfoHashHex: hex.EncodeToString(ih[:]),
		PieceLength: pieceLength,
		Pieces:      pieces,
		Files:       specs,
		TotalLength: offset,
	}, nil
}

func ParseMagnetInfoHash(magnet string) (string, error) {
	u, err := url.Parse(magnet)
	if err != nil || u.Scheme != "magnet" {
		return "", errors.New("invalid magnet URI")
	}
	xt := u.Query().Get("xt")
	if !strings.HasPrefix(strings.ToLower(xt), "urn:btih:") {
		return "", errors.New("magnet missing urn:btih")
	}
	ih := strings.ToLower(strings.TrimPrefix(xt, "urn:btih:"))
	if len(ih) != 40 {
		return "", fmt.Errorf("expected 40-char hex info_hash, got %d", len(ih))
	}
	return ih, nil
}
