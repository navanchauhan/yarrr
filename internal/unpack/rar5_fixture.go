package unpack

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
)

func appendVint(dst []byte, v uint64) []byte {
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
	content = appendVint(content, hdrType)
	content = appendVint(content, hdrFlags)
	if extraSize != nil {
		content = appendVint(content, *extraSize)
	}
	if dataSize != nil {
		content = appendVint(content, *dataSize)
	}
	content = append(content, body...)

	var sizeAndContent []byte
	sizeAndContent = appendVint(sizeAndContent, uint64(len(content)))
	sizeAndContent = append(sizeAndContent, content...)

	sum := crc32.ChecksumIEEE(sizeAndContent)
	out := make([]byte, 4+len(sizeAndContent))
	binary.LittleEndian.PutUint32(out[0:4], sum)
	copy(out[4:], sizeAndContent)
	return out
}

// BuildStoreRAR5 builds a valid spec-compliant uncompressed (Store) RAR5 archive in pure Go
// for deterministic conformance twins and unit tests without requiring external binaries.
func BuildStoreRAR5(entries map[string][]byte) []byte {
	var buf bytes.Buffer
	buf.Write([]byte("Rar!\x1a\x07\x01\x00"))

	// Main archive header (type 1, flags 0, archive flags 0).
	buf.Write(makeRAR5Block(1, 0, nil, nil, []byte{0x00}))

	for name, data := range entries {
		var body []byte
		// File flags: 0x0004 (CRC32 present).
		body = appendVint(body, 0x0004)
		body = appendVint(body, uint64(len(data))) // Unpacked size
		body = appendVint(body, 0o644)             // Attributes
		var crcBuf [4]byte
		binary.LittleEndian.PutUint32(crcBuf[:], crc32.ChecksumIEEE(data))
		body = append(body, crcBuf[:]...)
		body = appendVint(body, 0) // Compression info: version 0, Store (method 0)
		body = appendVint(body, 1) // Host OS: Unix
		body = appendVint(body, uint64(len(name)))
		body = append(body, []byte(name)...)

		ds := uint64(len(data))
		buf.Write(makeRAR5Block(2, 0x0002, nil, &ds, body))
		buf.Write(data)
	}

	// End of archive header (type 5, flags 0, end flags 0).
	buf.Write(makeRAR5Block(5, 0, nil, nil, []byte{0x00}))
	return buf.Bytes()
}

// BuildEncryptedRAR5 builds a valid RAR5 archive with an archive encryption header (type 4).
func BuildEncryptedRAR5() []byte {
	var buf bytes.Buffer
	buf.Write([]byte("Rar!\x1a\x07\x01\x00"))
	var body []byte
	body = appendVint(body, 0)  // Encryption version 0 (AES-256)
	body = appendVint(body, 0)  // Encryption flags
	body = append(body, 15)     // KDF count
	body = append(body, make([]byte, 16)...)
	buf.Write(makeRAR5Block(4, 0, nil, nil, body))
	return buf.Bytes()
}
