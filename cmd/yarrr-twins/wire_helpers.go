package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"net"
	"strings"
)

// Standalone wire helpers for yarrr-twins: ZERO imports from application internal/ packages (RULING-07).

func encodeYEnc(name string, payload []byte) []byte {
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

func encodeYEncPart(name string, fullPayload []byte, partNum, totalParts int, begin1, end1 int64) []byte {
	var buf bytes.Buffer
	seg := fullPayload[begin1-1 : end1]
	pcrc := crc32.ChecksumIEEE(seg)
	fmt.Fprintf(&buf, "=ybegin part=%d total=%d line=128 size=%d name=%s\r\n", partNum, totalParts, len(fullPayload), name)
	fmt.Fprintf(&buf, "=ypart begin=%d end=%d\r\n", begin1, end1)
	col := 0
	for _, b := range seg {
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
	if partNum == totalParts {
		fcrc := crc32.ChecksumIEEE(fullPayload)
		fmt.Fprintf(&buf, "=yend size=%d part=%d pcrc32=%08x crc32=%08x\r\n", len(seg), partNum, pcrc, fcrc)
	} else {
		fmt.Fprintf(&buf, "=yend size=%d part=%d pcrc32=%08x\r\n", len(seg), partNum, pcrc)
	}
	return buf.Bytes()
}

func serveMockNNTP(ln net.Listener, expectedUser, expectedPass string, articles map[string][]byte) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go func(c net.Conn) {
			defer c.Close()
			rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
			_, _ = rw.WriteString("200 Yarrr NNTP Twin Ready\r\n")
			_ = rw.Flush()
			authed := expectedUser == ""
			for {
				line, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimSpace(line)
				parts := strings.SplitN(line, " ", 3)
				cmd := strings.ToUpper(parts[0])
				switch cmd {
				case "AUTHINFO":
					if len(parts) >= 3 && strings.EqualFold(parts[1], "USER") {
						_, _ = rw.WriteString("381 Password required\r\n")
					} else if len(parts) >= 3 && strings.EqualFold(parts[1], "PASS") {
						if parts[2] == expectedPass {
							authed = true
							_, _ = rw.WriteString("281 Authentication accepted\r\n")
						} else {
							_, _ = rw.WriteString("481 Authentication rejected\r\n")
						}
					}
				case "BODY":
					if !authed {
						_, _ = rw.WriteString("480 Authentication required\r\n")
					} else if len(parts) >= 2 {
						id := strings.Trim(parts[1], "<>")
						if data, ok := articles[id]; ok {
							_, _ = rw.WriteString("222 0 <" + id + "> body\r\n")
							_, _ = rw.Write(data)
							if !bytes.HasSuffix(data, []byte("\r\n")) {
								_, _ = rw.WriteString("\r\n")
							}
							_, _ = rw.WriteString(".\r\n")
						} else {
							_, _ = rw.WriteString("430 No such article\r\n")
						}
					}
				case "QUIT":
					_, _ = rw.WriteString("205 Bye\r\n")
					_ = rw.Flush()
					return
				default:
					_, _ = rw.WriteString("500 Unknown command\r\n")
				}
				_ = rw.Flush()
			}
		}(conn)
	}
}

func appendRARVint(dst []byte, v uint64) []byte {
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		dst = append(dst, b)
		if v == 0 {
			return dst
		}
	}
}

func makeRAR5Block(hdrType, hdrFlags uint64, extraSize, dataSize *uint64, body []byte) []byte {
	var content []byte
	content = appendRARVint(content, hdrType)
	content = appendRARVint(content, hdrFlags)
	if extraSize != nil {
		content = appendRARVint(content, *extraSize)
	}
	if dataSize != nil {
		content = appendRARVint(content, *dataSize)
	}
	content = append(content, body...)

	var sizeAndContent []byte
	sizeAndContent = appendRARVint(sizeAndContent, uint64(len(content)))
	sizeAndContent = append(sizeAndContent, content...)

	sum := crc32.ChecksumIEEE(sizeAndContent)
	out := make([]byte, 4+len(sizeAndContent))
	binary.LittleEndian.PutUint32(out[0:4], sum)
	copy(out[4:], sizeAndContent)
	return out
}

func buildStoreRAR5(entries map[string][]byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte("Rar!\x1a\x07\x01\x00"))
	buf.Write(makeRAR5Block(1, 0, nil, nil, []byte{0x00}))
	for name, data := range entries {
		var body []byte
		body = appendRARVint(body, 0x0004)
		body = appendRARVint(body, uint64(len(data)))
		body = appendRARVint(body, 0o644)
		var crcBuf [4]byte
		binary.LittleEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(data))
		body = append(body, crcBuf[:]...)
		body = appendRARVint(body, 0)
		body = appendRARVint(body, 1)
		body = appendRARVint(body, uint64(len(name)))
		body = append(body, []byte(name)...)
		ds := uint64(len(data))
		buf.Write(makeRAR5Block(2, 0x0002, nil, &ds, body))
		buf.Write(data)
	}
	buf.Write(makeRAR5Block(5, 0, nil, nil, []byte{0x00}))
	return buf.Bytes()
}

func buildEncryptedRAR5() []byte {
	var buf bytes.Buffer
	buf.Write([]byte("Rar!\x1a\x07\x01\x00"))
	var body []byte
	body = appendRARVint(body, 0)
	body = appendRARVint(body, 0)
	body = append(body, 15)
	body = append(body, make([]byte, 16)...)
	buf.Write(makeRAR5Block(4, 0, nil, nil, body))
	return buf.Bytes()
}
