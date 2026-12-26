package bittorrent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/navanchauhan/yarrr/internal/airvpn"
	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/release"
)

type vpnTCPDialer struct {
	transport airvpn.BitTorrentTransport
}

func (d vpnTCPDialer) Dial(ctx context.Context, addr string) (net.Conn, error) {
	return d.transport.DialContext(ctx, "tcp", addr)
}

func (d vpnTCPDialer) DialerNetwork() string {
	return "tcp"
}

// SwarmRelocatingStorage implements anacrolix/torrent's storage.ClientImpl with
// zero-duplication good-citizen move-and-seed: downloads write to stagingDir, then
// RelocateAndKeepSeeding moves media files straight into the Jellyfin library folder
// and compacts skipped non-media files into a .partfile so active seeding continues
// seamlessly from the relocated files with 0 duplicated video bytes.
type SwarmRelocatingStorage struct {
	stagingDir string
	mu         sync.RWMutex
	torrents   map[string]*swarmTorrentStore // keyed by lowercase hex infohash
	preloaded  map[string]*swarmTorrentStore // pre-mapped spans for adopted & restart-restored seeds
}

func NewSwarmRelocatingStorage(stagingDir string) (*SwarmRelocatingStorage, error) {
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, err
	}
	return &SwarmRelocatingStorage{
		stagingDir: stagingDir,
		torrents:   make(map[string]*swarmTorrentStore),
		preloaded:  make(map[string]*swarmTorrentStore),
	}, nil
}

// RegisterPreMappedFromMaps primes storage with already-relocated library spans & partfile offsets
// so an adopted or restart-restored torrent immediately seeds from existing library files with zero staging writes.
func (s *SwarmRelocatingStorage) RegisterPreMappedFromMaps(infoHashHex string, pieceLength, totalLength int64, partfilePath string, maps []domain.TorrentFileMap, numPieces int, markAllComplete bool) {
	ihHex := strings.ToLower(infoHashHex)
	spans := make([]swarmSpan, len(maps))
	for i, m := range maps {
		spans[i] = swarmSpan{
			index:          m.TorrentFileIndex,
			relPath:        m.TorrentRelPath,
			offset:         m.TorrentByteOffset,
			length:         m.TorrentByteLength,
			kind:           SpanKind(m.StorageKind),
			diskPath:       m.DiskPath,
			partfileOffset: m.PartfileOffset,
		}
	}
	ts := &swarmTorrentStore{
		infoHashHex:  ihHex,
		pieceLength:  pieceLength,
		totalLength:  totalLength,
		partfilePath: partfilePath,
		spans:        spans,
		numPieces:    numPieces,
		allComplete:  markAllComplete,
	}
	s.mu.Lock()
	s.preloaded[ihHex] = ts
	s.mu.Unlock()
}

type swarmSpan struct {
	index          int
	relPath        string
	offset         int64
	length         int64
	kind           SpanKind
	diskPath       string
	partfileOffset int64
}

type swarmTorrentStore struct {
	mu            sync.RWMutex
	infoHashHex   string
	pieceLength   int64
	totalLength   int64
	partfilePath  string
	spans         []swarmSpan
	numPieces     int
	allComplete   bool
	completedBits []uint64
}

func (ts *swarmTorrentStore) isPieceComplete(idx int) bool {
	if idx < 0 {
		return false
	}
	if ts.allComplete {
		return ts.numPieces == 0 || idx < ts.numPieces
	}
	word := idx >> 6
	if word >= len(ts.completedBits) {
		return false
	}
	return (ts.completedBits[word] & (uint64(1) << uint(idx&63))) != 0
}

func (ts *swarmTorrentStore) setPieceComplete(idx int) {
	if idx < 0 || ts.allComplete {
		return
	}
	word := idx >> 6
	if word >= len(ts.completedBits) {
		grown := make([]uint64, word+1)
		copy(grown, ts.completedBits)
		ts.completedBits = grown
	}
	ts.completedBits[word] |= uint64(1) << uint(idx&63)
}

func (ts *swarmTorrentStore) clearPieceComplete(idx int) {
	if idx < 0 {
		return
	}
	if ts.allComplete {
		n := ts.numPieces
		if idx >= n {
			n = idx + 1
		}
		words := (n + 63) >> 6
		ts.completedBits = make([]uint64, words)
		for i := 0; i < ts.numPieces; i++ {
			ts.completedBits[i>>6] |= uint64(1) << uint(i&63)
		}
		ts.allComplete = false
	}
	word := idx >> 6
	if word < len(ts.completedBits) {
		ts.completedBits[word] &^= uint64(1) << uint(idx&63)
	}
}

func (s *SwarmRelocatingStorage) OpenTorrent(_ context.Context, info *metainfo.Info, infoHash metainfo.Hash) (storage.TorrentImpl, error) {
	ihHex := strings.ToLower(infoHash.HexString())
	s.mu.Lock()
	if pre, ok := s.preloaded[ihHex]; ok {
		delete(s.preloaded, ihHex)
		s.torrents[ihHex] = pre
		s.mu.Unlock()
		return storage.TorrentImpl{
			Piece: func(p metainfo.Piece) storage.PieceImpl {
				return &swarmPieceImpl{ts: pre, piece: p}
			},
			Close: func() error { return nil },
		}, nil
	}
	s.mu.Unlock()

	files := info.UpvertedFiles()
	spans := make([]swarmSpan, len(files))
	var off int64
	for i, f := range files {
		rel := f.DisplayPath(info)
		if rel == "" {
			rel = info.BestName()
		}
		spans[i] = swarmSpan{
			index:    i,
			relPath:  rel,
			offset:   off,
			length:   f.Length,
			kind:     SpanStaging,
			diskPath: filepath.Join(s.stagingDir, ihHex, filepath.FromSlash(rel)),
		}
		off += f.Length
	}
	ts := &swarmTorrentStore{
		infoHashHex: ihHex,
		pieceLength: info.PieceLength,
		totalLength: off,
		spans:       spans,
		numPieces:   info.NumPieces(),
	}
	s.mu.Lock()
	s.torrents[ihHex] = ts
	s.mu.Unlock()

	return storage.TorrentImpl{
		Piece: func(p metainfo.Piece) storage.PieceImpl {
			return &swarmPieceImpl{ts: ts, piece: p}
		},
		Close: func() error { return nil },
	}, nil
}

type swarmPieceImpl struct {
	ts    *swarmTorrentStore
	piece metainfo.Piece
}

func (p *swarmPieceImpl) ReadAt(b []byte, off int64) (int, error) {
	globalStart := p.piece.Offset() + off
	p.ts.mu.RLock()
	defer p.ts.mu.RUnlock()

	readTotal := 0
	for readTotal < len(b) {
		cursor := globalStart + int64(readTotal)
		if cursor >= p.ts.totalLength {
			return readTotal, io.EOF
		}
		matched := false
		for _, sp := range p.ts.spans {
			spEnd := sp.offset + sp.length
			if sp.offset <= cursor && cursor < spEnd {
				take := len(b) - readTotal
				if int64(take) > spEnd-cursor {
					take = int(spEnd - cursor)
				}
				diskPath := sp.diskPath
				fileOff := cursor - sp.offset
				if sp.kind == SpanBoundaryPartfile {
					diskPath = p.ts.partfilePath
					fileOff = sp.partfileOffset + (cursor - sp.offset)
				}
				f, err := os.Open(diskPath)
				if err != nil {
					return readTotal, err
				}
				n, rerr := f.ReadAt(b[readTotal:readTotal+take], fileOff)
				_ = f.Close()
				readTotal += n
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return readTotal, rerr
				}
				matched = true
				break
			}
		}
		if !matched {
			return readTotal, io.EOF
		}
	}
	return readTotal, nil
}

func (p *swarmPieceImpl) WriteAt(b []byte, off int64) (int, error) {
	globalStart := p.piece.Offset() + off
	p.ts.mu.Lock()
	defer p.ts.mu.Unlock()

	written := 0
	for written < len(b) {
		cursor := globalStart + int64(written)
		matched := false
		for _, sp := range p.ts.spans {
			spEnd := sp.offset + sp.length
			if sp.offset <= cursor && cursor < spEnd {
				take := len(b) - written
				if int64(take) > spEnd-cursor {
					take = int(spEnd - cursor)
				}
				if err := os.MkdirAll(filepath.Dir(sp.diskPath), 0o755); err != nil {
					return written, err
				}
				f, err := os.OpenFile(sp.diskPath, os.O_CREATE|os.O_RDWR, 0o644)
				if err != nil {
					return written, err
				}
				n, werr := f.WriteAt(b[written:written+take], cursor-sp.offset)
				cerr := f.Close()
				written += n
				if werr != nil {
					return written, werr
				}
				if cerr != nil {
					return written, cerr
				}
				matched = true
				break
			}
		}
		if !matched {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

func (p *swarmPieceImpl) MarkComplete() error {
	p.ts.mu.Lock()
	p.ts.setPieceComplete(p.piece.Index())
	p.ts.mu.Unlock()
	return nil
}

func (p *swarmPieceImpl) MarkNotComplete() error {
	p.ts.mu.Lock()
	p.ts.clearPieceComplete(p.piece.Index())
	p.ts.mu.Unlock()
	return nil
}

func (p *swarmPieceImpl) Completion() storage.Completion {
	p.ts.mu.RLock()
	ok := p.ts.isPieceComplete(p.piece.Index())
	p.ts.mu.RUnlock()
	return storage.Completion{Complete: ok, Ok: true}
}

// RelocateAndKeepSeeding moves target media files directly into their final Jellyfin library paths
// with zero video duplication, compacts skipped torrent files into partfilePath, deletes staging,
// and atomically updates the live anacrolix storage spans so seeding continues uninterrupted.
func (s *SwarmRelocatingStorage) RelocateAndKeepSeeding(infoHashHex, downloadID string, mediaTargets map[int]string, partfilePath string) ([]domain.TorrentFileMap, error) {
	s.mu.RLock()
	ts, ok := s.torrents[strings.ToLower(infoHashHex)]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("torrent storage %s not found", infoHashHex)
	}

	ts.mu.Lock()
	defer ts.mu.Unlock()

	allNames := make([]string, len(ts.spans))
	for i, sp := range ts.spans {
		allNames[i] = sp.relPath
	}
	if poisoned, reason := release.CheckPoison(allNames, false, nil); poisoned {
		return nil, fmt.Errorf("poison torrent rejected during relocation: %s", reason)
	}

	hasSkipped := false
	for idx := range ts.spans {
		if _, isMedia := mediaTargets[idx]; !isMedia {
			hasSkipped = true
			break
		}
	}

	var pfTmp *os.File
	var pfOff int64
	if hasSkipped {
		if err := os.MkdirAll(filepath.Dir(partfilePath), 0o755); err != nil {
			return nil, err
		}
		var err error
		pfTmp, err = os.Create(partfilePath + ".tmp")
		if err != nil {
			return nil, err
		}
	}

	newSpans := make([]swarmSpan, len(ts.spans))
	copy(newSpans, ts.spans)
	var stagingToDelete []string

	for idx, sp := range ts.spans {
		if _, isMedia := mediaTargets[idx]; !isMedia {
			src, err := os.Open(sp.diskPath)
			if err != nil {
				if pfTmp != nil {
					_ = pfTmp.Close()
					_ = os.Remove(partfilePath + ".tmp")
				}
				return nil, fmt.Errorf("open skipped file %s: %w", sp.diskPath, err)
			}
			n, cerr := io.Copy(pfTmp, src)
			_ = src.Close()
			if cerr != nil || n != sp.length {
				_ = pfTmp.Close()
				_ = os.Remove(partfilePath + ".tmp")
				return nil, fmt.Errorf("compact partfile for %s: %v", sp.relPath, cerr)
			}
			newSpans[idx].kind = SpanBoundaryPartfile
			newSpans[idx].diskPath = partfilePath
			newSpans[idx].partfileOffset = pfOff
			pfOff += n
			stagingToDelete = append(stagingToDelete, sp.diskPath)
		}
	}
	if pfTmp != nil {
		if err := pfTmp.Sync(); err != nil {
			_ = pfTmp.Close()
			return nil, err
		}
		if err := pfTmp.Close(); err != nil {
			return nil, err
		}
		if err := os.Rename(partfilePath+".tmp", partfilePath); err != nil {
			return nil, err
		}
		ts.partfilePath = partfilePath
	}

	for idx, dest := range mediaTargets {
		if idx < 0 || idx >= len(ts.spans) {
			return nil, fmt.Errorf("invalid media target index %d", idx)
		}
		if err := MoveZeroDuplication(ts.spans[idx].diskPath, dest); err != nil {
			return nil, fmt.Errorf("relocate media %s -> %s: %w", ts.spans[idx].diskPath, dest, err)
		}
		newSpans[idx].kind = SpanLibraryRelocated
		newSpans[idx].diskPath = dest
	}

	ts.spans = newSpans
	for _, p := range stagingToDelete {
		_ = os.Remove(p)
	}
	_ = os.RemoveAll(filepath.Join(s.stagingDir, ts.infoHashHex))

	maps := make([]domain.TorrentFileMap, len(ts.spans))
	for i, sp := range ts.spans {
		maps[i] = domain.TorrentFileMap{
			DownloadID:        downloadID,
			TorrentFileIndex:  sp.index,
			TorrentRelPath:    sp.relPath,
			TorrentByteOffset: sp.offset,
			TorrentByteLength: sp.length,
			StorageKind:       string(sp.kind),
			DiskPath:          sp.diskPath,
			PartfileOffset:    sp.partfileOffset,
		}
	}
	return maps, nil
}

// SwarmClient wraps github.com/anacrolix/torrent strictly bound to AirVPN transport
// and zero-duplication SwarmRelocatingStorage.
type SwarmClient struct {
	transport  airvpn.BitTorrentTransport
	storage    *SwarmRelocatingStorage
	client     *torrent.Client
	listener   net.Listener
	httpClient *http.Client
	mu         sync.RWMutex
	torrents   map[string]*torrent.Torrent
}

type SwarmOptions struct {
	StagingDir string
	DisableDHT bool // true for offline zero-egress local twin tests; false for live public swarms over AirVPN
}

func NewSwarmClient(ctx context.Context, transport airvpn.BitTorrentTransport, opts SwarmOptions) (*SwarmClient, error) {
	if !transport.IsAllowed() {
		return nil, airvpn.ErrVPNFailClosed
	}
	st, err := NewSwarmRelocatingStorage(opts.StagingDir)
	if err != nil {
		return nil, err
	}

	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = st
	cfg.Seed = true
	cfg.NoUpload = false
	cfg.NoDefaultPortForwarding = true
	cfg.DisableWebtorrent = true
	cfg.DisableTCP = true        // Never open host TCP listen socket; we add our AirVPN listener below.
	cfg.DialForPeerConns = false // Never use host default peer dialers; we add AirVPN dialer below.
	cfg.AcceptPeerConnections = true
	cfg.HTTPDialContext = transport.DialContext
	cfg.TrackerDialContext = transport.DialContext
	cfg.TrackerListenPacket = transport.ListenPacket
	cfg.ListenPacket = transport.ListenPacket
	cfg.DisableUTP = opts.DisableDHT
	cfg.NoDHT = opts.DisableDHT
	cfg.DisableIPv6 = true
	// Tune connection and peer watermarks so hundreds of concurrent zero-dup seeds stay
	// well within the standing/performance.md memory envelope without lock contention.
	cfg.EstablishedConnsPerTorrent = 16
	cfg.HalfOpenConnsPerTorrent = 4
	cfg.TotalHalfOpenConns = 24
	cfg.TorrentPeersHighWater = 40
	cfg.TorrentPeersLowWater = 15
	cfg.DropMutuallyCompletePeers = true

	cl, err := torrent.NewClient(cfg)
	if err != nil {
		return nil, fmt.Errorf("create anacrolix torrent client: %w", err)
	}
	cl.AddDialer(vpnTCPDialer{transport: transport})

	ln, err := transport.ListenTCP(ctx)
	if err != nil {
		cl.Close()
		return nil, fmt.Errorf("bind airvpn bittorrent listener: %w", err)
	}
	cl.AddListener(ln)

	httpCli := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: transport.DialContext,
		},
	}

	return &SwarmClient{
		transport:  transport,
		storage:    st,
		client:     cl,
		listener:   ln,
		httpClient: httpCli,
		torrents:   make(map[string]*torrent.Torrent),
	}, nil
}

func (sc *SwarmClient) ListenAddr() string {
	if sc.listener == nil {
		return ""
	}
	return sc.listener.Addr().String()
}

func (sc *SwarmClient) Close() {
	if sc.listener != nil {
		_ = sc.listener.Close()
	}
	if sc.client != nil {
		sc.client.Close()
	}
}

func (sc *SwarmClient) Storage() *SwarmRelocatingStorage {
	return sc.storage
}

func (sc *SwarmClient) AddSource(ctx context.Context, downloadURL string) (*torrent.Torrent, error) {
	if !sc.transport.IsAllowed() {
		return nil, airvpn.ErrVPNFailClosed
	}
	var (
		t   *torrent.Torrent
		err error
	)
	if strings.HasPrefix(downloadURL, "magnet:") {
		t, err = sc.client.AddMagnet(downloadURL)
	} else {
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
		if rerr != nil {
			return nil, rerr
		}
		resp, derr := sc.httpClient.Do(req)
		if derr != nil {
			return nil, derr
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("fetch torrent %s HTTP %d", downloadURL, resp.StatusCode)
		}
		raw, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			return nil, rerr
		}
		mi, perr := metainfo.Load(bytes.NewReader(raw))
		if perr != nil {
			return nil, fmt.Errorf("parse .torrent metainfo: %w", perr)
		}
		t, err = sc.client.AddTorrent(mi)
	}
	if err != nil {
		return nil, err
	}
	ih := strings.ToLower(t.InfoHash().HexString())
	sc.mu.Lock()
	sc.torrents[ih] = t
	sc.mu.Unlock()
	return t, nil
}

func (sc *SwarmClient) AddMetaInfoBytes(raw []byte) (*torrent.Torrent, error) {
	mi, err := metainfo.Load(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	t, err := sc.client.AddTorrent(mi)
	if err != nil {
		return nil, err
	}
	ih := strings.ToLower(t.InfoHash().HexString())
	sc.mu.Lock()
	sc.torrents[ih] = t
	sc.mu.Unlock()
	return t, nil
}

func (sc *SwarmClient) AddPreMappedSeedingTorrent(raw []byte, partfilePath string, maps []domain.TorrentFileMap) (*torrent.Torrent, error) {
	if !sc.transport.IsAllowed() {
		return nil, airvpn.ErrVPNFailClosed
	}
	mi, err := metainfo.Load(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse .torrent metainfo: %w", err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, fmt.Errorf("unmarshal torrent info: %w", err)
	}
	ih := strings.ToLower(mi.HashInfoBytes().HexString())
	sc.storage.RegisterPreMappedFromMaps(ih, info.PieceLength, info.TotalLength(), partfilePath, maps, info.NumPieces(), true)
	t, err := sc.client.AddTorrent(mi)
	if err != nil {
		return nil, err
	}
	sc.mu.Lock()
	sc.torrents[ih] = t
	sc.mu.Unlock()
	return t, nil
}

func (sc *SwarmClient) HasTorrent(infoHashHex string) bool {
	sc.mu.RLock()
	_, ok := sc.torrents[strings.ToLower(infoHashHex)]
	sc.mu.RUnlock()
	return ok
}

func (sc *SwarmClient) RelocateAndKeepSeeding(infoHashHex, downloadID string, mediaTargets map[int]string, partfilePath string) ([]domain.TorrentFileMap, error) {
	return sc.storage.RelocateAndKeepSeeding(infoHashHex, downloadID, mediaTargets, partfilePath)
}

func (sc *SwarmClient) Drop(infoHashHex string) {
	ih := strings.ToLower(infoHashHex)
	sc.mu.Lock()
	t := sc.torrents[ih]
	delete(sc.torrents, ih)
	sc.mu.Unlock()
	if t != nil {
		t.Drop()
	}
}
