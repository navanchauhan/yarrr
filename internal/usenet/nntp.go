package usenet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var ErrUsenetNoProgress = errors.New("usenet download no progress timeout")

const (
	defaultNNTPReadTimeout       = 45 * time.Second
	defaultUsenetNoProgressLimit = 120 * time.Second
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
	Server            ServerSpec
	RouteViaVPN       bool
	DialDirect        DialContextFunc
	DialVPN           DialContextFunc
	ReadTimeout       time.Duration
	NoProgressTimeout time.Duration

	activeConns atomic.Int64
	semOnce     sync.Once
	connSem     chan struct{}
}

func (c *Client) readTimeout() time.Duration {
	if c.ReadTimeout > 0 {
		return c.ReadTimeout
	}
	return defaultNNTPReadTimeout
}

func (c *Client) noProgressTimeout() time.Duration {
	if c.NoProgressTimeout > 0 {
		return c.NoProgressTimeout
	}
	return defaultUsenetNoProgressLimit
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
		connSem:     make(chan struct{}, spec.MaxConnections),
	}
}

func (c *Client) semaphore() chan struct{} {
	c.semOnce.Do(func() {
		if c.connSem == nil {
			maxC := c.Server.MaxConnections
			if maxC <= 0 {
				maxC = 50
			}
			c.connSem = make(chan struct{}, maxC)
		}
	})
	return c.connSem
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
	// ADV-14: enforce global Server.MaxConnections across all concurrent NZB downloads.
	sem := c.semaphore()
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-sem }

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				release()
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		nc, retryable, err := c.openNNTPOnce(ctx)
		if err == nil {
			return nc, nil
		}
		lastErr = err
		if !retryable {
			break
		}
	}
	release()
	return nil, lastErr
}

func (c *Client) openNNTPOnce(ctx context.Context) (*nntpConn, bool, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, false, err
	}
	c.activeConns.Add(1)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()
	_ = conn.SetDeadline(time.Now().Add(c.readTimeout()))
	tp := textproto.NewConn(conn)
	code, msg, err := tp.ReadCodeLine(20) // 200 or 201 greeting
	if err != nil {
		c.activeConns.Add(-1)
		_ = tp.Close()
		return nil, code == 502, fmt.Errorf("nntp greeting (%d %s): %w", code, msg, err)
	}
	if c.Server.Username != "" {
		id, err := tp.Cmd("AUTHINFO USER %s", c.Server.Username)
		if err != nil {
			c.activeConns.Add(-1)
			_ = tp.Close()
			return nil, false, err
		}
		tp.StartResponse(id)
		code, _, err := tp.ReadCodeLine(-1)
		tp.EndResponse(id)
		if err != nil {
			c.activeConns.Add(-1)
			_ = tp.Close()
			return nil, false, err
		}
		if code == 381 {
			id, err = tp.Cmd("AUTHINFO PASS %s", c.Server.Password)
			if err != nil {
				c.activeConns.Add(-1)
				_ = tp.Close()
				return nil, false, err
			}
			tp.StartResponse(id)
			code, _, err = tp.ReadCodeLine(281)
			tp.EndResponse(id)
			if err != nil {
				c.activeConns.Add(-1)
				_ = tp.Close()
				return nil, code == 502, fmt.Errorf("nntp auth failed (code %d)", code)
			}
		}
	}
	_ = conn.SetDeadline(time.Time{})
	return &nntpConn{conn: conn, tp: tp}, false, nil
}

func (c *Client) closeNNTP(nc *nntpConn) {
	if nc == nil {
		return
	}
	_ = nc.conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = nc.tp.Cmd("QUIT")
	_ = nc.tp.Close()
	c.activeConns.Add(-1)
	<-c.semaphore()
}

const maxPooledArticleBuf = 4 << 20 // 4 MiB cap so oversized articles aren't retained in pool

type nntpWorkerBufs struct {
	raw bytes.Buffer
	dec []byte
}

var nntpBufPool = sync.Pool{
	New: func() any {
		return &nntpWorkerBufs{
			dec: make([]byte, 0, 512<<10),
		}
	},
}

func (nc *nntpConn) fetchBodyInto(ctx context.Context, msgID string, buf *bytes.Buffer, timeout time.Duration) ([]byte, error) {
	if !strings.HasPrefix(msgID, "<") {
		msgID = "<" + msgID + ">"
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = nc.conn.SetDeadline(time.Now())
	})
	defer stopCancel()
	if timeout > 0 {
		_ = nc.conn.SetDeadline(time.Now().Add(timeout))
	}
	defer func() { _ = nc.conn.SetDeadline(time.Time{}) }()

	id, err := nc.tp.Cmd("BODY %s", msgID)
	if err != nil {
		return nil, err
	}
	nc.tp.StartResponse(id)
	defer nc.tp.EndResponse(id)
	if _, _, err := nc.tp.ReadCodeLine(222); err != nil {
		return nil, fmt.Errorf("nntp BODY %s: %w", msgID, err)
	}
	buf.Reset()
	if _, err := buf.ReadFrom(nc.tp.DotReader()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DownloadNZB downloads all segments using up to Server.MaxConnections concurrent TLS NNTP workers
// (bounded globally across concurrent downloads via connSem), decodes yEnc parts, and streams
// assembled files cleanly to disk via WriteAt to keep RSS low even on multi-GB releases.
func (c *Client) DownloadNZB(ctx context.Context, nzb *NZB, destDir string) ([]string, error) {
	return c.DownloadNZBWithProgress(ctx, nzb, destDir, nil)
}

// DownloadNZBWithProgress downloads an NZB while enforcing per-segment socket deadlines and a
// monotonic no-progress watchdog (ADV-23). onProgress is invoked as decoded bytes land so
// callers can persist durable progress and heartbeats without false-stalling slow downloads.
func (c *Client) DownloadNZBWithProgress(ctx context.Context, nzb *NZB, destDir string, onProgress func(doneBytes, totalBytes int64)) ([]string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}

	type segJob struct {
		fileIdx int
		segIdx  int
		msgID   string
	}
	var jobs []segJob
	var totalBytes int64
	for fi, f := range nzb.Files {
		for si, seg := range f.Segments {
			jobs = append(jobs, segJob{fileIdx: fi, segIdx: si, msgID: seg.MessageID})
			if seg.Bytes > 0 {
				totalBytes += seg.Bytes
			}
		}
	}

	workers := c.Server.MaxConnections
	if workers <= 0 {
		workers = 50
	}
	// Limit per-download goroutines when multiple downloads run so every job can make steady progress.
	if workers > 20 && len(jobs) > 20 {
		workers = 20
	}
	if workers > len(jobs) && len(jobs) > 0 {
		workers = len(jobs)
	}
	if workers < 1 {
		workers = 1
	}

	type fileAssembly struct {
		mu          sync.Mutex
		subjectName string
		name        string
		tmpPath     string
		finalPath   string
		fh          *os.File
		useWriteAt  bool
		seqParts    [][]byte
		fileCRC     uint32
		hasFileCRC  bool
	}
	assemblies := make([]*fileAssembly, len(nzb.Files))
	for fi, f := range nzb.Files {
		assemblies[fi] = &fileAssembly{
			subjectName: extractSubjectFilename(f.Subject),
			tmpPath:     filepath.Join(destDir, fmt.Sprintf(".nzb-file-%04d.tmp", fi)),
			seqParts:    make([][]byte, len(f.Segments)),
		}
	}
	cleanupAssemblies := func() {
		for _, a := range assemblies {
			a.mu.Lock()
			if a.fh != nil {
				_ = a.fh.Close()
				a.fh = nil
			}
			if a.tmpPath != "" {
				_ = os.Remove(a.tmpPath)
			}
			a.mu.Unlock()
		}
	}

	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobCh := make(chan segJob, len(jobs))
	for _, j := range jobs {
		jobCh <- j
	}
	close(jobCh)

	var (
		wg              sync.WaitGroup
		firstErr        error
		errOnce         sync.Once
		doneBytes       atomic.Int64
		startMono       = time.Now()
		lastProgElapsed atomic.Int64
		progMu          sync.Mutex
	)
	setErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	// Monotonic no-progress watchdog: cancels wedged NNTP downloads without touching slow-but-progressing ones.
	noProgLimit := c.noProgressTimeout()
	watchDone := make(chan struct{})
	var watchWg sync.WaitGroup
	if noProgLimit > 0 && len(jobs) > 0 {
		tickDur := noProgLimit / 4
		if tickDur < 20*time.Millisecond {
			tickDur = 20 * time.Millisecond
		}
		if tickDur > 5*time.Second {
			tickDur = 5 * time.Second
		}
		watchWg.Add(1)
		go func() {
			defer watchWg.Done()
			t := time.NewTicker(tickDur)
			defer t.Stop()
			for {
				select {
				case <-watchDone:
					return
				case <-dlCtx.Done():
					return
				case <-t.C:
					idle := time.Since(startMono) - time.Duration(lastProgElapsed.Load())
					if idle >= noProgLimit {
						setErr(fmt.Errorf("%w: no segment progress for %s", ErrUsenetNoProgress, idle.Round(time.Millisecond)))
						return
					}
				}
			}
		}()
	}

	readTimeout := c.readTimeout()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			nc, err := c.openNNTP(dlCtx)
			if err != nil {
				setErr(err)
				return
			}
			defer c.closeNNTP(nc)

			bufs := nntpBufPool.Get().(*nntpWorkerBufs)
			defer func() {
				if bufs.raw.Cap() <= maxPooledArticleBuf && cap(bufs.dec) <= maxPooledArticleBuf {
					bufs.raw.Reset()
					bufs.dec = bufs.dec[:0]
					nntpBufPool.Put(bufs)
				}
			}()

			for j := range jobCh {
				if dlCtx.Err() != nil {
					setErr(dlCtx.Err())
					return
				}
				body, err := nc.fetchBodyInto(dlCtx, j.msgID, &bufs.raw, readTimeout)
				if err != nil {
					setErr(err)
					return
				}
				part, err := DecodeYEncInto(body, bufs.dec)
				if err != nil {
					setErr(err)
					return
				}
				bufs.dec = part.Data[:0]
				a := assemblies[j.fileIdx]
				a.mu.Lock()
				if a.name == "" {
					yencName := filepath.Base(part.Name)
					if yencName == "." || yencName == "/" || yencName == ".." || yencName == "" {
						a.mu.Unlock()
						setErr(fmt.Errorf("unsafe yEnc filename: %q", part.Name))
						return
					}
					// ADV-16: Prefer quoted filename from NZB <file subject> when yEnc name is obfuscated
					// (e.g. multiple RAR volumes sharing identical yEnc name=tt49i0pr7xd1dqw).
					if a.subjectName != "" && (filepath.Ext(yencName) == "" || isKnownNZBExt(filepath.Ext(a.subjectName))) {
						a.name = a.subjectName
					} else {
						a.name = yencName
					}
				}
				if part.HasFileCRC {
					a.fileCRC = part.FileCRC32
					a.hasFileCRC = true
				}
				if part.Begin > 0 {
					a.useWriteAt = true
					if a.fh == nil {
						fh, ferr := os.OpenFile(a.tmpPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
						if ferr != nil {
							a.mu.Unlock()
							setErr(ferr)
							return
						}
						a.fh = fh
					}
					if _, werr := a.fh.WriteAt(part.Data, part.Begin-1); werr != nil {
						a.mu.Unlock()
						setErr(werr)
						return
					}
				} else {
					cp := make([]byte, len(part.Data))
					copy(cp, part.Data)
					a.seqParts[j.segIdx] = cp
				}
				a.mu.Unlock()

				done := doneBytes.Add(int64(len(part.Data)))
				lastProgElapsed.Store(int64(time.Since(startMono)))
				if onProgress != nil {
					progMu.Lock()
					onProgress(done, totalBytes)
					progMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	close(watchDone)
	watchWg.Wait()
	if firstErr != nil {
		cleanupAssemblies()
		return nil, firstErr
	}

	var written []string
	usedNames := map[string]int{}
	for _, a := range assemblies {
		if a.name == "" {
			continue
		}
		finalName := a.name
		if n := usedNames[finalName]; n > 0 {
			ext := filepath.Ext(finalName)
			stem := strings.TrimSuffix(finalName, ext)
			finalName = fmt.Sprintf("%s.%d%s", stem, n, ext)
		}
		usedNames[a.name]++
		a.finalPath = filepath.Join(destDir, finalName)
		if a.useWriteAt {
			if a.fh != nil {
				if a.hasFileCRC {
					if _, err := a.fh.Seek(0, io.SeekStart); err != nil {
						cleanupAssemblies()
						return nil, err
					}
					h := crc32.NewIEEE()
					if _, err := io.Copy(h, a.fh); err != nil {
						cleanupAssemblies()
						return nil, err
					}
					if got := h.Sum32(); got != a.fileCRC {
						cleanupAssemblies()
						return nil, fmt.Errorf("yenc whole-file crc32 mismatch for %s: got %08x want %08x", a.name, got, a.fileCRC)
					}
				}
				if err := a.fh.Close(); err != nil {
					cleanupAssemblies()
					return nil, err
				}
				a.fh = nil
			}
		} else {
			var buf bytes.Buffer
			for _, data := range a.seqParts {
				if len(data) > 0 {
					buf.Write(data)
				}
			}
			if err := os.WriteFile(a.tmpPath, buf.Bytes(), 0o644); err != nil {
				cleanupAssemblies()
				return nil, err
			}
		}
		if err := os.Rename(a.tmpPath, a.finalPath); err != nil {
			cleanupAssemblies()
			return nil, err
		}
		a.tmpPath = ""
		written = append(written, a.finalPath)
	}
	return written, nil
}

func extractSubjectFilename(subject string) string {
	start := strings.IndexByte(subject, '"')
	if start < 0 {
		return ""
	}
	end := strings.IndexByte(subject[start+1:], '"')
	if end <= 0 {
		return ""
	}
	raw := strings.TrimSpace(subject[start+1 : start+1+end])
	base := filepath.Base(strings.ReplaceAll(raw, "\\", "/"))
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	return base
}

func isKnownNZBExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".rar", ".zip", ".7z", ".mkv", ".mp4", ".avi", ".mov", ".m4v", ".ts", ".par2", ".sfv", ".nfo", ".srt":
		return true
	}
	if len(ext) == 4 && ext[0] == '.' && (ext[1] == 'r' || ext[1] == 'R' || ext[1] == 's' || ext[1] == 'S') {
		return ext[2] >= '0' && ext[2] <= '9' && ext[3] >= '0' && ext[3] <= '9'
	}
	return false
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
