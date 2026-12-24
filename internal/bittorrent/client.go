package bittorrent

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/navanchauhan/yarrr/internal/airvpn"
)

const (
	pstr            = "BitTorrent protocol"
	msgUnchoke      = 1
	msgInterested   = 2
	msgBitfield     = 5
	msgRequest      = 6
	msgPiece        = 7
	maxBlockSize    = 16384
)

// Engine is Yarrr's native Go BitTorrent client.
// It ONLY accepts an airvpn.BitTorrentTransport — physically preventing host-interface leaks.
type Engine struct {
	transport airvpn.BitTorrentTransport
	peerID    [20]byte

	mu       sync.RWMutex
	torrents map[[20]byte]*RelocatingStorage
	uploaded atomic.Int64
	paused   atomic.Bool
	listener net.Listener
}

func NewEngine(transport airvpn.BitTorrentTransport) *Engine {
	var pid [20]byte
	copy(pid[:], "-YR0010-0123456789ab")
	return &Engine{
		transport: transport,
		peerID:    pid,
		torrents:  make(map[[20]byte]*RelocatingStorage),
	}
}

func (e *Engine) RegisterTorrent(st *RelocatingStorage) {
	e.mu.Lock()
	e.torrents[st.Meta().InfoHash] = st
	e.mu.Unlock()
}

func (e *Engine) PauseForVPNDown() {
	e.paused.Store(true)
	e.mu.Lock()
	ln := e.listener
	e.listener = nil
	e.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
}

func (e *Engine) ResumeAfterVPNUp() {
	e.paused.Store(false)
}

func (e *Engine) UploadedBytes() int64 {
	return e.uploaded.Load()
}

// StartSeeder listens exclusively on the AirVPN transport's forwarded port and serves verified
// pieces directly from RelocatingStorage (library files + boundary .partfile).
func (e *Engine) StartSeeder(ctx context.Context) (string, error) {
	if !e.transport.IsAllowed() {
		return "", airvpn.ErrVPNFailClosed
	}
	ln, err := e.transport.ListenTCP(ctx)
	if err != nil {
		return "", err
	}
	e.mu.Lock()
	e.listener = ln
	e.mu.Unlock()
	e.paused.Store(false)

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if e.paused.Load() || !e.transport.IsAllowed() {
				_ = conn.Close()
				continue
			}
			go e.servePeer(conn)
		}
	}()
	return ln.Addr().String(), nil
}

func writeHandshake(w io.Writer, infoHash, peerID [20]byte) error {
	var buf [68]byte
	buf[0] = byte(len(pstr))
	copy(buf[1:20], pstr)
	copy(buf[28:48], infoHash[:])
	copy(buf[48:68], peerID[:])
	_, err := w.Write(buf[:])
	return err
}

func readHandshake(r io.Reader) ([20]byte, [20]byte, error) {
	var buf [68]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return [20]byte{}, [20]byte{}, err
	}
	if buf[0] != byte(len(pstr)) || string(buf[1:20]) != pstr {
		return [20]byte{}, [20]byte{}, errors.New("invalid BitTorrent protocol handshake")
	}
	var ih, pid [20]byte
	copy(ih[:], buf[28:48])
	copy(pid[:], buf[48:68])
	return ih, pid, nil
}

func writePeerMsg(w io.Writer, msgID byte, payload []byte) error {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(1+len(payload)))
	hdr[4] = msgID
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func readPeerMsg(r io.Reader) (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 {
		return 0, nil, nil // keep-alive
	}
	if n > 2*1024*1024 {
		return 0, nil, fmt.Errorf("peer message too large: %d", n)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return body[0], body[1:], nil
}

func (e *Engine) servePeer(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	ih, _, err := readHandshake(conn)
	if err != nil {
		return
	}
	e.mu.RLock()
	st, ok := e.torrents[ih]
	e.mu.RUnlock()
	if !ok {
		return
	}
	if err := writeHandshake(conn, ih, e.peerID); err != nil {
		return
	}
	// Announce full bitfield + unchoke immediately (good-citizen seeder).
	bfLen := (len(st.Meta().Pieces) + 7) / 8
	bf := bytes.Repeat([]byte{0xFF}, bfLen)
	if err := writePeerMsg(conn, msgBitfield, bf); err != nil {
		return
	}
	if err := writePeerMsg(conn, msgUnchoke, nil); err != nil {
		return
	}

	for {
		if e.paused.Load() || !e.transport.IsAllowed() {
			return
		}
		msgID, payload, err := readPeerMsg(conn)
		if err != nil {
			return
		}
		if msgID == msgRequest && len(payload) == 12 {
			pieceIdx := int(binary.BigEndian.Uint32(payload[0:4]))
			begin := int(binary.BigEndian.Uint32(payload[4:8]))
			length := int(binary.BigEndian.Uint32(payload[8:12]))
			pieceData, err := st.ReadPiece(pieceIdx)
			if err != nil || begin < 0 || begin+length > len(pieceData) {
				return
			}
			resp := make([]byte, 8+length)
			binary.BigEndian.PutUint32(resp[0:4], uint32(pieceIdx))
			binary.BigEndian.PutUint32(resp[4:8], uint32(begin))
			copy(resp[8:], pieceData[begin:begin+length])
			if err := writePeerMsg(conn, msgPiece, resp); err != nil {
				return
			}
			e.uploaded.Add(int64(length))
		}
	}
}

// DownloadFromPeer connects strictly via the AirVPN transport, fetches every piece from peerAddr,
// verifies every piece SHA-1 hash, and stores it in targetStorage.
func (e *Engine) DownloadFromPeer(ctx context.Context, peerAddr string, target *RelocatingStorage) error {
	if !e.transport.IsAllowed() {
		return airvpn.ErrVPNFailClosed
	}
	conn, err := e.transport.DialContext(ctx, "tcp", peerAddr)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	ih := target.Meta().InfoHash
	if err := writeHandshake(conn, ih, e.peerID); err != nil {
		return err
	}
	peerIH, _, err := readHandshake(conn)
	if err != nil {
		return err
	}
	if peerIH != ih {
		return errors.New("peer info_hash mismatch")
	}
	if err := writePeerMsg(conn, msgInterested, nil); err != nil {
		return err
	}

	// Wait for unchoke.
	for {
		id, _, err := readPeerMsg(conn)
		if err != nil {
			return err
		}
		if id == msgUnchoke {
			break
		}
	}

	meta := target.Meta()
	for p := range meta.Pieces {
		start, end, err := target.pieceBounds(p)
		if err != nil {
			return err
		}
		pieceLen := int(end - start)
		pieceBuf := make([]byte, pieceLen)
		for off := 0; off < pieceLen; off += maxBlockSize {
			blkLen := maxBlockSize
			if off+blkLen > pieceLen {
				blkLen = pieceLen - off
			}
			var req [12]byte
			binary.BigEndian.PutUint32(req[0:4], uint32(p))
			binary.BigEndian.PutUint32(req[4:8], uint32(off))
			binary.BigEndian.PutUint32(req[8:12], uint32(blkLen))
			if err := writePeerMsg(conn, msgRequest, req[:]); err != nil {
				return err
			}
			for {
				id, payload, err := readPeerMsg(conn)
				if err != nil {
					return err
				}
				if id == msgPiece && len(payload) >= 8 {
					gotIdx := int(binary.BigEndian.Uint32(payload[0:4]))
					gotBegin := int(binary.BigEndian.Uint32(payload[4:8]))
					if gotIdx == p && gotBegin == off {
						copy(pieceBuf[off:off+blkLen], payload[8:])
						break
					}
				}
			}
		}
		if err := target.WritePiece(p, pieceBuf); err != nil {
			return err
		}
	}
	e.RegisterTorrent(target)
	return nil
}
