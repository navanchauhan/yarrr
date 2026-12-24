package main

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"github.com/navanchauhan/yarrr/internal/airvpn"
)

// wireGuardNetstackBackend runs an in-process userspace WireGuard tunnel (wireguard-go + gVisor netstack).
// Zero root privileges, zero external VPN container, zero host network fallback for BitTorrent.
type wireGuardNetstackBackend struct {
	dev  *device.Device
	tnet *netstack.Net
}

func newWireGuardNetstackBackend(_ context.Context, wgCfg airvpn.WireGuardConfig, _ int) (airvpn.TunnelBackend, error) {
	uapi, err := wgCfg.ToUAPI()
	if err != nil {
		return nil, err
	}

	var localAddrs []netip.Addr
	for _, raw := range wgCfg.Addresses {
		ipPart := strings.Split(raw, "/")[0]
		if addr, err := netip.ParseAddr(strings.TrimSpace(ipPart)); err == nil {
			localAddrs = append(localAddrs, addr)
		}
	}
	if len(localAddrs) == 0 {
		localAddrs = []netip.Addr{netip.MustParseAddr("10.128.0.2")}
	}

	var dnsAddrs []netip.Addr
	for _, raw := range wgCfg.DNS {
		if addr, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil {
			dnsAddrs = append(dnsAddrs, addr)
		}
	}
	if len(dnsAddrs) == 0 {
		dnsAddrs = []netip.Addr{netip.MustParseAddr("10.128.0.1")}
	}

	mtu := wgCfg.MTU
	if mtu <= 0 {
		mtu = 1320
	}

	tunDev, tnet, err := netstack.CreateNetTUN(localAddrs, dnsAddrs, mtu)
	if err != nil {
		return nil, fmt.Errorf("create userspace wireguard netstack tun: %w", err)
	}
	dev := device.NewDevice(tunDev, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		return nil, fmt.Errorf("configure wireguard device: %w", err)
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, fmt.Errorf("bring up wireguard device: %w", err)
	}
	return &wireGuardNetstackBackend{dev: dev, tnet: tnet}, nil
}

func (b *wireGuardNetstackBackend) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return b.tnet.DialContext(ctx, network, addr)
}

func (b *wireGuardNetstackBackend) ListenTCP(port int) (net.Listener, error) {
	return b.tnet.ListenTCP(&net.TCPAddr{Port: port})
}

func (b *wireGuardNetstackBackend) ListenPacket(port int) (net.PacketConn, error) {
	return b.tnet.ListenUDP(&net.UDPAddr{Port: port})
}

func (b *wireGuardNetstackBackend) LookupHost(ctx context.Context, host string) ([]string, error) {
	return b.tnet.LookupContextHost(ctx, host)
}

func (b *wireGuardNetstackBackend) Close() error {
	b.dev.Close()
	return nil
}
