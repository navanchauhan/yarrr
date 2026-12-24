package usenet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

type ServerSpec struct {
	Name           string
	Host           string
	Port           int
	TLS            bool
	TLSConfig      *tls.Config
	MaxConnections int
	Username       string
	Password       string
}

type Client struct {
	Server      ServerSpec
	RouteViaVPN bool
	DialDirect  DialContextFunc
	DialVPN     DialContextFunc

	activeConns atomic.Int64
}

func NewClient(spec ServerSpec, routeViaVPN bool, dialVPN DialContextFunc) *Client {
	if spec.Port == 0 {
		spec.Port = 563
	}
	if spec.MaxConnections <= 0 {
		spec.MaxConnections = 50
	}
	return &Client{
		Server:      spec,
		RouteViaVPN: routeViaVPN,
		DialDirect:  (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		DialVPN:     dialVPN,
	}
}

func (c *Client) ActiveConnections() int {
	return int(c.activeConns.Load())
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	addr := fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port)
	var dialFn DialContextFunc
	if c.RouteViaVPN {
		if c.DialVPN == nil {
			return nil, errors.New("usenet route_usenet_via_vpn=true but AirVPN tunnel dialer unavailable (fail-closed)")
		}
		dialFn = c.DialVPN
	} else {
		dialFn = c.DialDirect
	}

	rawConn, err := dialFn(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if !c.Server.TLS {
		return rawConn, nil
	}
	tlsCfg := c.Server.TLSConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{ServerName: c.Server.Host, MinVersion: tls.VersionTLS12}
	}
	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("nntp tls handshake: %w", err)
	}
	return tlsConn, nil
}

type nntpConn struct {
	conn net.Conn
	tp   *textproto.Conn
}

func (c *Client) openNNTP(ctx context.Context) (*nntpConn, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	c.activeConns.Add(1)
	tp := textproto.NewConn(conn)
	code, msg, err := tp.ReadCodeLine(20) // 200 or 201 greeting
	if err != nil {
		c.activeConns.Add(-1)
		_ = tp.Close()
		return nil, fmt.Errorf("nntp greeting (%d %s): %w", code, msg, err)
	}
	if c.Server.Username != "" {
		id, err := tp.Cmd("AUTHINFO USER %s", c.Server.Username)
		if err != nil {
			c.activeConns.Add(-1)
			_ = tp.Close()
			return nil, err
		}
		tp.StartResponse(id)
		code, _, err := tp.ReadCodeLine(-1)
		tp.EndResponse(id)
		if err != nil {
			c.activeConns.Add(-1)
			_ = tp.Close()
			return nil, err
		}
		if code == 381 {
			id, err = tp.Cmd("AUTHINFO PASS %s", c.Server.Password)
			if err != nil {
				c.activeConns.Add(-1)
				_ = tp.Close()
				return nil, err
			}
			tp.StartResponse(id)
			code, _, err = tp.ReadCodeLine(281)
			tp.EndResponse(id)
			if err != nil {
				c.activeConns.Add(-1)
				_ = tp.Close()
				return nil, fmt.Errorf("nntp auth failed (code %d)", code)
			}
		}
	}
	return &nntpConn{conn: conn, tp: tp}, nil
}

func (c *Client) closeNNTP(nc *nntpConn) {
	if nc == nil {
		return
	}
	_, _ = nc.tp.Cmd("QUIT")
	_ = nc.tp.Close()
	c.activeConns.Add(-1)
}

func (nc *nntpConn) fetchBody(msgID string) ([]byte, error) {
	if !strings.HasPrefix(msgID, "<") {
		msgID = "<" + msgID + ">"
	}
	id, err := nc.tp.Cmd("BODY %s", msgID)
	if err != nil {
		return nil, err
	}
	nc.tp.StartResponse(id)
	defer nc.tp.EndResponse(id)
	if _, _, err := nc.tp.ReadCodeLine(222); err != nil {
		return nil, fmt.Errorf("nntp BODY %s: %w", msgID, err)
	}
	return nc.tp.ReadDotBytes()
}

// DownloadNZB downloads all segments using up to Server.MaxConnections concurrent TLS NNTP workers,
// decodes yEnc parts, and writes assembled files cleanly into destDir.
func (c *Client) DownloadNZB(ctx context.Context, nzb *NZB, destDir string) ([]string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}

	type segJob struct {
		fileIdx int
		segIdx  int
		msgID   string
	}
	var jobs []segJob
	for fi, f := range nzb.Files {
		for si, seg := range f.Segments {
			jobs = append(jobs, segJob{fileIdx: fi, segIdx: si, msgID: seg.MessageID})
		}
	}

	workers := c.Server.MaxConnections
	if workers > len(jobs) && len(jobs) > 0 {
		workers = len(jobs)
	}
	if workers < 1 {
		workers = 1
	}

	results := make([][]*YEncPart, len(nzb.Files))
	for fi, f := range nzb.Files {
		results[fi] = make([]*YEncPart, len(f.Segments))
	}

	jobCh := make(chan segJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var (
		wg       sync.WaitGroup
		firstErr error
		errOnce  sync.Once
		mu       sync.Mutex
	)
	setErr := func(err error) {
		errOnce.Do(func() { firstErr = err })
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			nc, err := c.openNNTP(ctx)
			if err != nil {
				setErr(err)
				return
			}
			defer c.closeNNTP(nc)

			for j := range jobCh {
				if ctx.Err() != nil {
					setErr(ctx.Err())
					return
				}
				body, err := nc.fetchBody(j.msgID)
				if err != nil {
					setErr(err)
					return
				}
				part, err := DecodeYEnc(body)
				if err != nil {
					setErr(err)
					return
				}
				mu.Lock()
				results[j.fileIdx][j.segIdx] = part
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}

	var written []string
	for fi := range nzb.Files {
		parts := results[fi]
		if len(parts) == 0 || parts[0] == nil {
			continue
		}
		name := filepath.Base(parts[0].Name)
		if name == "." || name == "/" || name == ".." || name == "" {
			return nil, fmt.Errorf("unsafe yEnc filename: %q", parts[0].Name)
		}
		outPath := filepath.Join(destDir, name)
		var buf bytes.Buffer
		for _, p := range parts {
			if p != nil {
				buf.Write(p.Data)
			}
		}
		tmp := outPath + ".tmp"
		if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, outPath); err != nil {
			return nil, err
		}
		written = append(written, outPath)
	}
	return written, nil
}

// ParitySet provides PAR2-style block verification and parity recovery for damaged blocks.
type ParitySet struct {
	BlockSize    int
	BlockHashes  [][32]byte
	ParityBlocks [][]byte // XOR parity over blocks for deterministic single-block recovery
}

func BuildParitySet(data []byte, blockSize int) ParitySet {
	if blockSize <= 0 {
		blockSize = 4096
	}
	numBlocks := (len(data) + blockSize - 1) / blockSize
	hashes := make([][32]byte, numBlocks)
	xorParity := make([]byte, blockSize)
	for i := 0; i < numBlocks; i++ {
		start := i * blockSize
		end := start + blockSize
		if end > len(data) {
			end = len(data)
		}
		blk := make([]byte, blockSize)
		copy(blk, data[start:end])
		hashes[i] = sha256.Sum256(blk)
		for j := 0; j < blockSize; j++ {
			xorParity[j] ^= blk[j]
		}
	}
	return ParitySet{BlockSize: blockSize, BlockHashes: hashes, ParityBlocks: [][]byte{xorParity}}
}

// VerifyAndRepair checks block SHA-256 hashes and repairs up to len(ParityBlocks) damaged blocks.
func VerifyAndRepair(data []byte, ps ParitySet) ([]byte, int, error) {
	numBlocks := len(ps.BlockHashes)
	repaired := make([]byte, len(data))
	copy(repaired, data)

	var bad []int
	for i := 0; i < numBlocks; i++ {
		start := i * ps.BlockSize
		end := start + ps.BlockSize
		if end > len(repaired) {
			end = len(repaired)
		}
		blk := make([]byte, ps.BlockSize)
		copy(blk, repaired[start:end])
		if sha256.Sum256(blk) != ps.BlockHashes[i] {
			bad = append(bad, i)
		}
	}
	if len(bad) == 0 {
		return repaired, 0, nil
	}
	if len(bad) > len(ps.ParityBlocks) {
		return nil, 0, fmt.Errorf("par2_unrepairable: %d corrupt blocks exceed %d recovery blocks", len(bad), len(ps.ParityBlocks))
	}
	if len(bad) == 1 {
		target := bad[0]
		rec := make([]byte, ps.BlockSize)
		copy(rec, ps.ParityBlocks[0])
		for i := 0; i < numBlocks; i++ {
			if i == target {
				continue
			}
			start := i * ps.BlockSize
			end := start + ps.BlockSize
			if end > len(repaired) {
				end = len(repaired)
			}
			blk := make([]byte, ps.BlockSize)
			copy(blk, repaired[start:end])
			for j := 0; j < ps.BlockSize; j++ {
				rec[j] ^= blk[j]
			}
		}
		if sha256.Sum256(rec) != ps.BlockHashes[target] {
			return nil, 0, errors.New("par2_unrepairable: reconstructed block failed hash verification")
		}
		start := target * ps.BlockSize
		end := start + ps.BlockSize
		if end > len(repaired) {
			end = len(repaired)
		}
		copy(repaired[start:end], rec[:end-start])
		return repaired, 1, nil
	}
	return nil, 0, errors.New("par2_unrepairable")
}

// ServeMockNNTP serves a lightweight TLS NNTP server (used by local twin and tests).
func ServeMockNNTP(ln net.Listener, expectedUser, expectedPass string, articles map[string][]byte) error {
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
