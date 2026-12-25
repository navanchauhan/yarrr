package airvpn

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
)

var (
	ErrVPNFailClosed = errors.New("airvpn kill-switch active: bittorrent traffic blocked (fail-closed, zero host fallback)")
)

// TunnelBackend abstracts the in-process WireGuard userspace netstack (or loopback test twin).
type TunnelBackend interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	ListenTCP(port int) (net.Listener, error)
	ListenPacket(port int) (net.PacketConn, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
	Close() error
}

// TunnelFactory brings up a new TunnelBackend for a WireGuardConfig + forwarded port.
type TunnelFactory func(ctx context.Context, wgCfg WireGuardConfig, forwardedPort int) (TunnelBackend, error)

// BitTorrentTransport is the ONLY network surface passed into internal/bittorrent.
// By construction, BitTorrent has no direct access to host net.Dial or host DNS.
type BitTorrentTransport interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	ListenTCP(ctx context.Context) (net.Listener, error)
	ListenPacket(network, addr string) (net.PacketConn, error)
	LookupHost(ctx context.Context, host string) ([]string, error)
	IsAllowed() bool
}

type Manager struct {
	mu                 sync.RWMutex
	enabled            bool
	state              domain.AirVPNState
	wgCfg              WireGuardConfig
	serverName         string
	forwardedPort      int
	backend            TunnelBackend
	factory            TunnelFactory
	apiClient          *APIClient
	onTunnelDown       func()
	onTunnelUp         func()
	autoHealEnabled    bool
	autoHealRotations  int
	lastHealthCheckAt  *time.Time
	preferredCountries []string
}

func NewManager(enabled bool, wgCfg WireGuardConfig, forwardedPort int, apiClient *APIClient, factory TunnelFactory) *Manager {
	st := domain.AirVPNDisconnected
	if !enabled {
		st = domain.AirVPNDisabled
	}
	return &Manager{
		enabled:       enabled,
		state:         st,
		wgCfg:         wgCfg,
		forwardedPort: forwardedPort,
		apiClient:     apiClient,
		factory:       factory,
	}
}

func (m *Manager) SetOnTunnelDown(fn func()) {
	m.mu.Lock()
	m.onTunnelDown = fn
	m.mu.Unlock()
}

func (m *Manager) SetOnTunnelUp(fn func()) {
	m.mu.Lock()
	m.onTunnelUp = fn
	m.mu.Unlock()
}

func (m *Manager) ConfigureAutoHeal(enabled bool, preferredCountries []string) {
	m.mu.Lock()
	m.autoHealEnabled = enabled
	m.preferredCountries = append([]string(nil), preferredCountries...)
	m.mu.Unlock()
}

// CheckHealthOnce verifies the AirVPN tunnel state and fail-closed auto-heals/rotates if down.
func (m *Manager) CheckHealthOnce(ctx context.Context) domain.AirVPNHealth {
	now := time.Now().UTC()
	m.mu.Lock()
	m.lastHealthCheckAt = &now
	needsHeal := m.enabled && m.autoHealEnabled && (m.state != domain.AirVPNUp || m.backend == nil)
	hasAPI := m.apiClient != nil
	countries := append([]string(nil), m.preferredCountries...)
	m.mu.Unlock()

	if needsHeal {
		if hasAPI {
			if _, err := m.SelectBestServer(ctx, countries); err == nil {
				m.mu.Lock()
				m.autoHealRotations++
				m.mu.Unlock()
			}
		} else {
			if err := m.Connect(ctx); err == nil {
				m.mu.Lock()
				m.autoHealRotations++
				m.mu.Unlock()
			}
		}
	}
	return m.Status()
}

// StartHealthLoop periodically runs fail-closed tunnel health checks and auto-rotates on sustained drops.
func (m *Manager) StartHealthLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.CheckHealthOnce(ctx)
		}
	}
}

func (m *Manager) Status() domain.AirVPNHealth {
	m.mu.RLock()
	defer m.mu.RUnlock()
	allowed := !m.enabled || (m.state == domain.AirVPNUp && m.backend != nil)
	return domain.AirVPNHealth{
		Enabled:           m.enabled,
		State:             m.state,
		BitTorrentAllowed: allowed,
		Server:            m.serverName,
		ForwardedPort:     m.forwardedPort,
		AutoHealEnabled:   m.autoHealEnabled,
		AutoHealRotations: m.autoHealRotations,
		LastHealthCheckAt: m.lastHealthCheckAt,
	}
}

func (m *Manager) IsAllowed() bool {
	return m.Status().BitTorrentAllowed
}

// Connect brings up the in-process AirVPN tunnel. Fails closed on any handshake/backend error.
func (m *Manager) Connect(ctx context.Context) error {
	m.mu.Lock()
	if !m.enabled {
		m.state = domain.AirVPNDisabled
		m.mu.Unlock()
		return nil
	}
	if m.factory == nil {
		m.state = domain.AirVPNDisconnected
		m.mu.Unlock()
		return fmt.Errorf("%w: no tunnel backend factory configured", ErrVPNFailClosed)
	}
	m.state = domain.AirVPNConnecting
	wgCfg := m.wgCfg
	port := m.forwardedPort
	factory := m.factory
	m.mu.Unlock()

	backend, err := factory(ctx, wgCfg, port)
	if err != nil {
		m.DropTunnel()
		return fmt.Errorf("%w: %v", ErrVPNFailClosed, err)
	}

	m.mu.Lock()
	if m.backend != nil {
		_ = m.backend.Close()
	}
	m.backend = backend
	m.state = domain.AirVPNUp
	upCB := m.onTunnelUp
	m.mu.Unlock()
	if upCB != nil {
		upCB()
	}
	return nil
}

// DropTunnel immediately engages the fail-closed kill-switch and notifies BitTorrent jobs to pause.
func (m *Manager) DropTunnel() {
	m.mu.Lock()
	var prev TunnelBackend
	if m.backend != nil {
		prev = m.backend
		m.backend = nil
	}
	if m.enabled {
		m.state = domain.AirVPNDisconnected
	} else {
		m.state = domain.AirVPNDisabled
	}
	cb := m.onTunnelDown
	m.mu.Unlock()

	if prev != nil {
		_ = prev.Close()
	}
	if cb != nil {
		cb()
	}
}

// SelectBestServer transitions to ROTATING (halting BT traffic FIRST), queries AirVPN API,
// updates endpoint & forwarded port, and brings up the new tunnel.
func (m *Manager) SelectBestServer(ctx context.Context, preferredCountries []string) (APIDiscoveryResult, error) {
	m.mu.Lock()
	if !m.enabled {
		m.mu.Unlock()
		return APIDiscoveryResult{}, errors.New("airvpn is disabled")
	}
	if m.apiClient == nil {
		m.mu.Unlock()
		return APIDiscoveryResult{}, errors.New("airvpn api client not configured")
	}
	// INV-VPN-4: Halt BitTorrent traffic BEFORE endpoint swap!
	oldBackend := m.backend
	m.backend = nil
	m.state = domain.AirVPNRotating
	cb := m.onTunnelDown
	api := m.apiClient
	m.mu.Unlock()

	if oldBackend != nil {
		_ = oldBackend.Close()
	}
	if cb != nil {
		cb()
	}

	res, err := api.DiscoverBestServerAndPort(ctx, preferredCountries)
	if err != nil {
		m.DropTunnel()
		return APIDiscoveryResult{}, err
	}

	m.mu.Lock()
	m.serverName = res.BestServer.PublicName
	if res.BestServer.WGEndpoint != "" {
		m.wgCfg.Endpoint = res.BestServer.WGEndpoint
	}
	if res.ForwardedPort > 0 {
		m.forwardedPort = res.ForwardedPort
	}
	m.mu.Unlock()

	if err := m.Connect(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// DialContext strictly enforces Hard Invariant #1 (fail-closed kill-switch, zero host fallback).
func (m *Manager) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	m.mu.RLock()
	enabled := m.enabled
	state := m.state
	backend := m.backend
	m.mu.RUnlock()

	if !enabled {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	if state != domain.AirVPNUp || backend == nil {
		return nil, ErrVPNFailClosed
	}
	return backend.DialContext(ctx, network, addr)
}

func (m *Manager) ListenTCP(ctx context.Context) (net.Listener, error) {
	m.mu.RLock()
	enabled := m.enabled
	state := m.state
	backend := m.backend
	port := m.forwardedPort
	m.mu.RUnlock()

	if !enabled {
		return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	}
	if state != domain.AirVPNUp || backend == nil {
		return nil, ErrVPNFailClosed
	}
	return backend.ListenTCP(port)
}

func (m *Manager) ListenPacket(network, addr string) (net.PacketConn, error) {
	m.mu.RLock()
	enabled := m.enabled
	state := m.state
	backend := m.backend
	port := m.forwardedPort
	m.mu.RUnlock()

	if !enabled {
		return net.ListenPacket(network, addr)
	}
	if state != domain.AirVPNUp || backend == nil {
		return nil, ErrVPNFailClosed
	}
	return backend.ListenPacket(port)
}

func (m *Manager) LookupHost(ctx context.Context, host string) ([]string, error) {
	m.mu.RLock()
	enabled := m.enabled
	state := m.state
	backend := m.backend
	m.mu.RUnlock()

	if !enabled {
		return net.DefaultResolver.LookupHost(ctx, host)
	}
	if state != domain.AirVPNUp || backend == nil {
		return nil, ErrVPNFailClosed
	}
	return backend.LookupHost(ctx, host)
}

// LoopbackBackend provides an offline tunnel backend for zero-network twin testing.
type LoopbackBackend struct {
	mu          sync.Mutex
	closed      bool
	dialedAddrs []string
}

func NewLoopbackBackend() *LoopbackBackend {
	return &LoopbackBackend{}
}

func (b *LoopbackBackend) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, ErrVPNFailClosed
	}
	b.dialedAddrs = append(b.dialedAddrs, addr)
	b.mu.Unlock()
	return (&net.Dialer{}).DialContext(ctx, network, addr)
}

func (b *LoopbackBackend) ListenTCP(port int) (net.Listener, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrVPNFailClosed
	}
	// Port 0 allocates an ephemeral port on loopback for offline tests; explicit ports bind if free.
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil && port != 0 {
		return net.Listen("tcp", "127.0.0.1:0")
	}
	return ln, err
}

func (b *LoopbackBackend) ListenPacket(port int) (net.PacketConn, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrVPNFailClosed
	}
	return net.ListenPacket("udp", "127.0.0.1:0")
}

func (b *LoopbackBackend) LookupHost(_ context.Context, host string) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrVPNFailClosed
	}
	return []string{"127.0.0.1"}, nil
}

func (b *LoopbackBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}
