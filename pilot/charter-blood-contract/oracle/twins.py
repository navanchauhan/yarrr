#!/usr/bin/env python3
"""
Self-contained pure-Python offline Synthetic Digital Twins for Yarrr External Judge.
Zero Go dependencies. Zero imports from candidate source. Zero external network egress.

Implements:
- Pocket ID OIDC/JWKS (RS256 via openssl) + minting valid/expired/nbf tokens
- TMDB v3 & TVDB v4 (nested data.series, Season 0, aliases, originalLanguage)
- Indexers: NZBgeek (Newznab + query-less RSS), native TPB, native YTS, disabled LimeTorrents
- NewsDemon-style TLS NNTP with yEnc single/multi-part (pcrc32+crc32), concurrent conn tracking,
  configurable wedge/delay/502 fault injection, ZIP (clean, zip-slip, ADV-01 backslash),
  RAR5 (clean with 0x04 payload bytes & encrypted, ADV-09)
- AirVPN API + BEP-3 compact HTTP tracker + pure-Python BitTorrent v1 TCP peer seeder
- OpenSubtitles REST API v1 enforcing Accept: application/json (503 on omission, ADV-13)
- Jellyfin & Trakt API v2 twins
"""

from __future__ import annotations

import base64
import hashlib
import http.server
import io
import json
from pathlib import Path
import socket
import ssl
import struct
import subprocess
import threading
import time
import urllib.parse
import zipfile
import zlib


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def bencode(obj) -> bytes:
    if isinstance(obj, bool):
        return f"i{1 if obj else 0}e".encode("ascii")
    if isinstance(obj, int):
        return f"i{obj}e".encode("ascii")
    if isinstance(obj, bytes):
        return f"{len(obj)}:".encode("ascii") + obj
    if isinstance(obj, str):
        b = obj.encode("utf-8")
        return f"{len(b)}:".encode("ascii") + b
    if isinstance(obj, list):
        return b"l" + b"".join(bencode(x) for x in obj) + b"e"
    if isinstance(obj, dict):
        items = sorted((k.encode("utf-8") if isinstance(k, str) else k, v) for k, v in obj.items())
        return b"d" + b"".join(bencode(k) + bencode(v) for k, v in items) + b"e"
    raise TypeError(type(obj))


def make_zip_bytes(entries: list[tuple[str, bytes]]) -> bytes:
    buf = io.BytesIO()
    with zipfile.ZipFile(buf, "w", compression=zipfile.ZIP_STORED) as zf:
        for name, data in entries:
            zf.writestr(name, data)
    return buf.getvalue()


def _rar5_vint(v: int) -> bytes:
    out = bytearray()
    while True:
        b = v & 0x7F
        v >>= 7
        if v:
            b |= 0x80
        out.append(b)
        if not v:
            return bytes(out)


def _rar5_block(hdr_type: int, hdr_flags: int, data_size: int | None, body: bytes) -> bytes:
    content = bytearray()
    content.extend(_rar5_vint(hdr_type))
    content.extend(_rar5_vint(hdr_flags))
    if data_size is not None:
        content.extend(_rar5_vint(data_size))
    content.extend(body)
    size_and_content = _rar5_vint(len(content)) + bytes(content)
    crc = zlib.crc32(size_and_content) & 0xFFFFFFFF
    return struct.pack("<I", crc) + size_and_content


def make_store_rar5(entries: list[tuple[str, bytes]]) -> bytes:
    out = bytearray(b"Rar!\x1a\x07\x01\x00")
    out.extend(_rar5_block(1, 0, None, b"\x00"))
    for name, data in entries:
        nb = name.encode("utf-8")
        body = bytearray()
        body.extend(_rar5_vint(0x0004))  # CRC32 present
        body.extend(_rar5_vint(len(data)))
        body.extend(_rar5_vint(0o644))
        body.extend(struct.pack("<I", zlib.crc32(data) & 0xFFFFFFFF))
        body.extend(_rar5_vint(0))  # Store
        body.extend(_rar5_vint(1))  # Unix
        body.extend(_rar5_vint(len(nb)))
        body.extend(nb)
        out.extend(_rar5_block(2, 0x0002, len(data), bytes(body)))
        out.extend(data)
    out.extend(_rar5_block(5, 0, None, b"\x00"))
    return bytes(out)


def make_encrypted_rar5() -> bytes:
    out = bytearray(b"Rar!\x1a\x07\x01\x00")
    body = _rar5_vint(0) + _rar5_vint(0) + bytes([15]) + (b"\x00" * 16)
    out.extend(_rar5_block(4, 0, None, body))
    return bytes(out)


def yenc_encode_body(payload: bytes) -> bytes:
    out = bytearray()
    col = 0
    for b in payload:
        c = (b + 42) % 256
        if c in (0x00, 0x0D, 0x0A, ord("=")) or (col == 0 and c == ord(".")):
            out.append(ord("="))
            out.append((c + 64) % 256)
            col += 2
        else:
            out.append(c)
            col += 1
        if col >= 128:
            out.extend(b"\r\n")
            col = 0
    if col > 0:
        out.extend(b"\r\n")
    return bytes(out)


def yenc_single(name: str, payload: bytes) -> bytes:
    crc = zlib.crc32(payload) & 0xFFFFFFFF
    hdr = f"=ybegin line=128 size={len(payload)} name={name}\r\n".encode("ascii")
    ftr = f"=yend size={len(payload)} crc32={crc:08x}\r\n".encode("ascii")
    return hdr + yenc_encode_body(payload) + ftr


def yenc_part(name: str, full: bytes, part_num: int, total: int, begin1: int, end1: int) -> bytes:
    seg = full[begin1 - 1 : end1]
    pcrc = zlib.crc32(seg) & 0xFFFFFFFF
    hdr = (
        f"=ybegin part={part_num} total={total} line=128 size={len(full)} name={name}\r\n"
        f"=ypart begin={begin1} end={end1}\r\n"
    ).encode("ascii")
    if part_num == total:
        fcrc = zlib.crc32(full) & 0xFFFFFFFF
        ftr = f"=yend size={len(seg)} part={part_num} pcrc32={pcrc:08x} crc32={fcrc:08x}\r\n".encode("ascii")
    else:
        ftr = f"=yend size={len(seg)} part={part_num} pcrc32={pcrc:08x}\r\n".encode("ascii")
    return hdr + yenc_encode_body(seg) + ftr


def make_self_signed_cert(tmp: Path) -> tuple[Path, Path]:
    cert = tmp / "nntp_cert.pem"
    key = tmp / "nntp_key.pem"
    subprocess.run(
        [
            "openssl", "req", "-x509", "-newkey", "rsa:2048",
            "-keyout", str(key), "-out", str(cert),
            "-days", "1", "-nodes", "-subj", "/CN=127.0.0.1",
            "-addext", "subjectAltName=IP:127.0.0.1,DNS:localhost",
        ],
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return cert, key


class RSAJwtSigner:
    """Pure-stdlib + openssl RS256 signer for Pocket ID OIDC twin."""

    def __init__(self, tmp: Path, kid: str = "twin-k1"):
        self.kid = kid
        self.priv_path = tmp / "oidc_rsa_priv.pem"
        subprocess.run(
            ["openssl", "genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", str(self.priv_path)],
            check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        txt = subprocess.check_output(
            ["openssl", "pkey", "-in", str(self.priv_path), "-text", "-noout"],
            text=True, stderr=subprocess.DEVNULL,
        )
        mod_hex = []
        in_mod = False
        exp_val = 65537
        for line in txt.splitlines():
            s = line.strip()
            if s.startswith("modulus:"):
                in_mod = True
                continue
            if in_mod:
                if s.startswith("publicExponent:"):
                    in_mod = False
                    parts = s.split()
                    if len(parts) >= 2:
                        exp_val = int(parts[1])
                    continue
                mod_hex.append(s.replace(":", ""))
        n_int = int("".join(mod_hex), 16)
        n_bytes = n_int.to_bytes((n_int.bit_length() + 7) // 8, "big")
        e_bytes = exp_val.to_bytes((exp_val.bit_length() + 7) // 8, "big")
        self.jwk = {"kty": "RSA", "kid": self.kid, "alg": "RS256", "n": b64url(n_bytes), "e": b64url(e_bytes)}

    def sign(self, claims: dict) -> str:
        hdr = b64url(json.dumps({"alg": "RS256", "kid": self.kid, "typ": "JWT"}, separators=(",", ":")).encode("utf-8"))
        pld = b64url(json.dumps(claims, separators=(",", ":")).encode("utf-8"))
        signing_input = f"{hdr}.{pld}".encode("ascii")
        sig = subprocess.check_output(
            ["openssl", "dgst", "-sha256", "-sign", str(self.priv_path)],
            input=signing_input,
            stderr=subprocess.DEVNULL,
        )
        return f"{hdr}.{pld}.{b64url(sig)}"


class PurePythonBTSeeder:
    """Minimal BEP-3 BitTorrent v1 loopback seeder serving exact pieces over TCP."""

    def __init__(self, torrent_name: str, files: list[tuple[list[str], bytes]], tracker_url: str, piece_len: int = 16384):
        self.piece_len = piece_len
        self.stream = b"".join(data for _, data in files)
        self.num_pieces = (len(self.stream) + piece_len - 1) // piece_len
        pieces = b"".join(
            hashlib.sha1(self.stream[i : i + piece_len]).digest()
            for i in range(0, len(self.stream), piece_len)
        )
        info = {
            "name": torrent_name,
            "piece length": piece_len,
            "pieces": pieces,
            "files": [{"length": len(data), "path": parts} for parts, data in files],
        }
        info_bytes = bencode(info)
        self.info_hash = hashlib.sha1(info_bytes).digest()
        self.info_hash_hex = self.info_hash.hex()
        self.torrent_bytes = bencode({"announce": tracker_url, "info": info})
        self.peer_id = b"-YT0001-012345678901"

        self._stop = threading.Event()
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(("127.0.0.1", 0))
        self.port = self._sock.getsockname()[1]
        self._sock.listen(16)
        self._sock.settimeout(0.25)
        self._thread = threading.Thread(target=self._accept_loop, daemon=True)
        self._thread.start()

    def _accept_loop(self):
        while not self._stop.is_set():
            try:
                conn, _ = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            threading.Thread(target=self._handle_peer, args=(conn,), daemon=True).start()

    def _recv_exact(self, conn: socket.socket, n: int) -> bytes | None:
        buf = bytearray()
        while len(buf) < n:
            try:
                chunk = conn.recv(n - len(buf))
            except OSError:
                return None
            if not chunk:
                return None
            buf.extend(chunk)
        return bytes(buf)

    def _handle_peer(self, conn: socket.socket):
        try:
            conn.settimeout(10.0)
            hs = self._recv_exact(conn, 68)
            if not hs or hs[:20] != b"\x13BitTorrent protocol" or hs[28:48] != self.info_hash:
                return
            conn.sendall(b"\x13BitTorrent protocol" + (b"\x00" * 8) + self.info_hash + self.peer_id)

            bf_len = (self.num_pieces + 7) // 8
            bf = bytearray(bf_len)
            for idx in range(self.num_pieces):
                bf[idx // 8] |= 1 << (7 - (idx % 8))
            conn.sendall(struct.pack(">IB", 1 + bf_len, 5) + bytes(bf))
            conn.sendall(struct.pack(">IB", 1, 1))  # UNCHOKE

            while not self._stop.is_set():
                hdr = self._recv_exact(conn, 4)
                if not hdr:
                    break
                msg_len = struct.unpack(">I", hdr)[0]
                if msg_len == 0:
                    continue
                payload = self._recv_exact(conn, msg_len)
                if not payload:
                    break
                msg_id = payload[0]
                if msg_id == 6 and len(payload) == 13:  # REQUEST
                    p_idx, begin, length = struct.unpack(">III", payload[1:13])
                    off = p_idx * self.piece_len + begin
                    block = self.stream[off : off + length]
                    conn.sendall(struct.pack(">IBII", 9 + len(block), 7, p_idx, begin) + block)
                elif msg_id == 2:  # INTERESTED -> ensure unchoked
                    conn.sendall(struct.pack(">IB", 1, 1))
        except Exception:
            pass
        finally:
            try:
                conn.close()
            except Exception:
                pass

    def close(self):
        self._stop.set()
        try:
            self._sock.close()
        except Exception:
            pass


class SyntheticTLSNNTPServer:
    """Loopback TLS NNTP server with connection tracking and deterministic fault injection."""

    def __init__(
        self,
        cert: Path,
        key: Path,
        articles: dict[str, bytes],
        expected_user: str = "twinuser",
        expected_pass: str = "twinpass",
        wedge_first_n: int = 0,
        seg_delay_s: float = 0.0,
        transient_502_first_n: int = 0,
    ):
        self.articles = dict(articles)
        self.expected_user = expected_user
        self.expected_pass = expected_pass
        self.wedge_first_n = wedge_first_n
        self.seg_delay_s = seg_delay_s
        self.transient_502_first_n = transient_502_first_n

        self.lock = threading.Lock()
        self.body_requests = 0
        self.wedged_count = 0
        self.active_conns = 0
        self.peak_conns = 0
        self.total_conns = 0
        self.transient_502_sent = 0
        self._stop = threading.Event()

        self.ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        self.ctx.load_cert_chain(str(cert), str(key))
        self._sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._sock.bind(("127.0.0.1", 0))
        self.port = self._sock.getsockname()[1]
        self._sock.listen(64)
        self._sock.settimeout(0.25)
        self._thread = threading.Thread(target=self._accept_loop, daemon=True)
        self._thread.start()

    def _accept_loop(self):
        while not self._stop.is_set():
            try:
                raw, _ = self._sock.accept()
            except socket.timeout:
                continue
            except OSError:
                break
            threading.Thread(target=self._handle_conn, args=(raw,), daemon=True).start()

    def _handle_conn(self, raw_conn: socket.socket):
        conn = None
        with self.lock:
            self.active_conns += 1
            self.total_conns += 1
            if self.active_conns > self.peak_conns:
                self.peak_conns = self.active_conns
        try:
            raw_conn.settimeout(12.0)
            conn = self.ctx.wrap_socket(raw_conn, server_side=True)
            with self.lock:
                send_502 = self.transient_502_sent < self.transient_502_first_n
                if send_502:
                    self.transient_502_sent += 1
            if send_502:
                conn.sendall(b"502 Service temporarily unavailable\r\n")
                return
            conn.sendall(b"200 Yarrr External Judge NNTP Twin Ready\r\n")
            buf = b""
            authed = self.expected_user == ""
            while not self._stop.is_set():
                while b"\n" not in buf:
                    chunk = conn.recv(4096)
                    if not chunk:
                        return
                    buf += chunk
                line_b, buf = buf.split(b"\n", 1)
                line = line_b.decode("utf-8", "replace").strip()
                if not line:
                    continue
                parts = line.split(" ", 2)
                cmd = parts[0].upper()
                if cmd == "AUTHINFO" and len(parts) >= 3:
                    sub = parts[1].upper()
                    if sub == "USER":
                        conn.sendall(b"381 Password required\r\n")
                    elif sub == "PASS":
                        if parts[2] == self.expected_pass:
                            authed = True
                            conn.sendall(b"281 Authentication accepted\r\n")
                        else:
                            conn.sendall(b"481 Authentication rejected\r\n")
                elif cmd == "BODY" and len(parts) >= 2:
                    if not authed:
                        conn.sendall(b"480 Authentication required\r\n")
                        continue
                    msg_id = parts[1].strip("<>")
                    with self.lock:
                        self.body_requests += 1
                        should_wedge = self.wedged_count < self.wedge_first_n
                        if should_wedge:
                            self.wedged_count += 1
                    if should_wedge:
                        while not self._stop.is_set():
                            time.sleep(0.2)
                        return
                    if self.seg_delay_s > 0:
                        time.sleep(self.seg_delay_s)
                    data = self.articles.get(msg_id)
                    if data is None:
                        conn.sendall(b"430 No such article\r\n")
                    else:
                        conn.sendall(f"222 0 <{msg_id}> body\r\n".encode("ascii"))
                        conn.sendall(data)
                        if not data.endswith(b"\r\n"):
                            conn.sendall(b"\r\n")
                        conn.sendall(b".\r\n")
                elif cmd == "QUIT":
                    conn.sendall(b"205 Bye\r\n")
                    return
                else:
                    conn.sendall(b"500 Unknown command\r\n")
        except Exception:
            pass
        finally:
            try:
                (conn or raw_conn).close()
            except Exception:
                pass
            with self.lock:
                self.active_conns -= 1

    def close(self):
        self._stop.set()
        try:
            self._sock.close()
        except Exception:
            pass


class FullSyntheticTwinSuite:
    """Complete offline 9-twin HTTP + TLS NNTP + BitTorrent seeder harness."""

    def __init__(self, tmp: Path, seeds_dir: Path, nntp_extra_articles: dict[str, bytes] | None = None,
                 nntp_wedge_first_n: int = 0, nntp_seg_delay_s: float = 0.0, nntp_transient_502: int = 0):
        self.tmp = tmp
        self.seeds_dir = seeds_dir
        self.tmdb_seed = json.loads((seeds_dir / "tmdb.seed.json").read_text(encoding="utf-8"))
        self.tvdb_seed = json.loads((seeds_dir / "tvdb.seed.json").read_text(encoding="utf-8"))
        self.airvpn_seed = json.loads((seeds_dir / "airvpn.seed.json").read_text(encoding="utf-8"))
        self.opensub_seed = json.loads((seeds_dir / "opensubtitles.seed.json").read_text(encoding="utf-8"))
        self.jellyfin_seed = json.loads((seeds_dir / "jellyfin.seed.json").read_text(encoding="utf-8"))
        self.trakt_seed = json.loads((seeds_dir / "trakt.seed.json").read_text(encoding="utf-8"))

        self.lock = threading.Lock()
        self.jellyfin_notifications: list[str] = []
        self.jellyfin_refreshes = 0
        self.limetorrents_hits = 0
        self.opensubtitles_logins = 0
        self.opensubtitles_missing_accept_503 = 0
        self.opensubtitles_requests_with_accept = 0
        self.fault_airvpn_503 = False

        self.signer = RSAJwtSigner(tmp)
        self.http_port = free_port()
        self.base_url = f"http://127.0.0.1:{self.http_port}"

        # Pure-Python BitTorrent seeder for Dune (2021)
        self.bt_seeder = PurePythonBTSeeder(
            "Dune.2021.1080p.BluRay.YTS",
            [
                (["README.txt"], b"YTS Twin Seeder\n"),
                (["Dune.2021.1080p.BluRay.YTS.mp4"], b"DUNE-1-TWIN-VIDEO-STREAM-" * 4096),
                (["Sample.mp4"], b"SAMPLE-CLIP-" * 2048),
            ],
            tracker_url=f"{self.base_url}/tracker/announce",
        )

        # Build NNTP yEnc articles (including ADV-01 backslash ZIP, ADV-09 RAR5 w/ 0x04 bytes + enc RAR5,
        # ADV-14 multi-part yEnc, ADV-16 obfuscated same-yenc-name, ADV-17 corrupt yEnc)
        clean_zip = make_zip_bytes([
            ("Dune.Part.Two.2024.1080p.BluRay.mkv", b"DUNE-PART-TWO-USENET-VIDEO-" * 2048),
        ])
        upgrade_zip = make_zip_bytes([
            ("Dune.Part.Two.2024.1080p.Remux.mkv", b"DUNE-PART-TWO-UPGRADE-REMUX-" * 2560),
        ])
        slip_zip = make_zip_bytes([
            ("../../../etc/evil.mkv", b"zip-slip-attack"),
        ])
        win_backslash_zip = make_zip_bytes([
            ("..\\..\\outside_win.mkv", b"windows-backslash-traversal-attack"),
        ])
        # ADV-09: deliberately embed 0x04 bytes inside clean RAR5 payload!
        rar5_payload_with_0x04 = (b"\x04\x04INCEPTION-RAR5-0x04-CLEAN-VIDEO-\x04\x04") * 1600
        clean_rar5 = make_store_rar5([("Inception.2010.1080p.BluRay.mkv", rar5_payload_with_0x04)])
        enc_rar5 = make_encrypted_rar5()
        sev_zip = make_zip_bytes([
            ("Severance.S01E01.1080p.WEB-DL.mkv", b"SEVERANCE-S01E01-RSS-VIDEO-" * 2048),
        ])
        sev_mid = len(sev_zip) // 2
        sev_nfo = b"Severance S01E01 NFO companion\n"
        corrupt_yenc = (
            b"=ybegin part=1 total=1 line=128 size=16 name=Inception.Corrupt.rar\r\n"
            b"=ypart begin=1 end=16\r\ncorrupt-bytes!!!\r\n"
            b"=yend size=16 part=1 pcrc32=deadbeef\r\n"
        )
        articles = {
            "dune2-seg1@newsdemon.twin": yenc_single("Dune.Part.Two.2024.zip", clean_zip),
            "dune2-upg1@newsdemon.twin": yenc_single("Dune.Part.Two.2024.Upgrade.zip", upgrade_zip),
            "zipslip-seg1@newsdemon.twin": yenc_single("Evil.zip", slip_zip),
            "winbackslash-seg1@newsdemon.twin": yenc_single("EvilWin.zip", win_backslash_zip),
            "inception-enc-rar@newsdemon.twin": yenc_single("Inception.2010.Encrypted.rar", enc_rar5),
            "inception-corrupt@newsdemon.twin": corrupt_yenc,
            "inception-clean-rar@newsdemon.twin": yenc_single("Inception.2010.Clean.rar", clean_rar5),
            "severance-s01e01-nfo@newsdemon.twin": yenc_single("tt49i0pr7xd1dqw", sev_nfo),
            "severance-s01e01-p1@newsdemon.twin": yenc_part("tt49i0pr7xd1dqw", sev_zip, 1, 2, 1, sev_mid),
            "severance-s01e01-p2@newsdemon.twin": yenc_part("tt49i0pr7xd1dqw", sev_zip, 2, 2, sev_mid + 1, len(sev_zip)),
        }
        if nntp_extra_articles:
            articles.update(nntp_extra_articles)

        cert, key = make_self_signed_cert(tmp)
        self.nntp = SyntheticTLSNNTPServer(
            cert, key, articles,
            wedge_first_n=nntp_wedge_first_n,
            seg_delay_s=nntp_seg_delay_s,
            transient_502_first_n=nntp_transient_502,
        )
        self._start_http()

    def mint_jwt(self, sub: str = "agent-twin", scope: str = "yarrr:read", aud: str = "yarrr",
                 exp_offset_s: int = 3600, nbf_offset_s: int | None = None) -> str:
        now = int(time.time())
        claims = {
            "iss": f"{self.base_url}/pocketid",
            "sub": sub,
            "aud": aud,
            "exp": now + exp_offset_s,
            "scope": scope,
        }
        if nbf_offset_s is not None:
            claims["nbf"] = now + nbf_offset_s
        return self.signer.sign(claims)

    def _start_http(self):
        suite = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def _send(self, code: int, ctype: str, body: bytes):
                self.send_response(code)
                self.send_header("Content-Type", ctype)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def _send_json(self, code: int, obj):
                self._send(code, "application/json", json.dumps(obj).encode("utf-8"))

            def _read_json(self) -> dict:
                n = int(self.headers.get("Content-Length", "0"))
                if n <= 0:
                    return {}
                raw = self.rfile.read(n).decode("utf-8", "replace")
                try:
                    return json.loads(raw)
                except Exception:
                    return {}

            def do_GET(self):
                parsed = urllib.parse.urlsplit(self.path)
                p = parsed.path
                qs = urllib.parse.parse_qs(parsed.query)

                if p == "/_twin/state":
                    with suite.lock:
                        self._send_json(200, {
                            "jellyfin_notifications": list(suite.jellyfin_notifications),
                            "jellyfin_refreshes": suite.jellyfin_refreshes,
                            "limetorrents_hits": suite.limetorrents_hits,
                            "opensubtitles_logins": suite.opensubtitles_logins,
                            "opensubtitles_missing_accept_503": suite.opensubtitles_missing_accept_503,
                            "opensubtitles_requests_with_accept": suite.opensubtitles_requests_with_accept,
                            "dune1_info_hash": suite.bt_seeder.info_hash_hex,
                            "bt_seeder_port": suite.bt_seeder.port,
                            "nntp_peak_conns": suite.nntp.peak_conns,
                        })
                    return

                if p == "/pocketid/.well-known/openid-configuration":
                    self._send_json(200, {
                        "issuer": f"{suite.base_url}/pocketid",
                        "jwks_uri": f"{suite.base_url}/pocketid/.well-known/jwks.json",
                    })
                    return

                if p == "/pocketid/.well-known/jwks.json":
                    self._send_json(200, {"keys": [suite.signer.jwk]})
                    return

                if p.startswith("/tmdb/"):
                    sub = p[len("/tmdb"):]
                    movies = suite.tmdb_seed.get("movies", [])
                    cols = suite.tmdb_seed.get("collections", [])
                    if sub == "/search/movie":
                        q = (qs.get("query", [""])[0]).lower()
                        res = [
                            {
                                "id": int(m["tmdb_id"]), "title": m["title"],
                                "release_date": f"{int(m['year'])}-01-01", "overview": m["overview"],
                            }
                            for m in movies if q in m["title"].lower()
                        ]
                        self._send_json(200, {"results": res})
                        return
                    if sub == "/search/collection":
                        res = [{"id": int(c["tmdb_id"]), "name": c["title"], "overview": c["overview"]} for c in cols]
                        self._send_json(200, {"results": res})
                        return
                    if sub.startswith("/movie/"):
                        mid = int(sub[len("/movie/"):])
                        for m in movies:
                            if int(m["tmdb_id"]) == mid:
                                in_cin = m.get("in_cinemas_date") or f"{int(m['year'])}-03-01"
                                dig = m.get("digital_release_date", "")
                                phys = m.get("physical_release_date", "")
                                rd = []
                                if in_cin:
                                    rd.append({"type": 3, "release_date": in_cin + "T00:00:00.000Z"})
                                if dig:
                                    rd.append({"type": 4, "release_date": dig + "T00:00:00.000Z"})
                                if phys:
                                    rd.append({"type": 5, "release_date": phys + "T00:00:00.000Z"})
                                self._send_json(200, {
                                    "id": mid, "imdb_id": m.get("imdb_id", ""), "title": m["title"],
                                    "release_date": in_cin, "in_cinemas_date": in_cin,
                                    "digital_release_date": dig, "physical_release_date": phys,
                                    "runtime": int(m["runtime_minutes"]), "overview": m["overview"],
                                    "release_dates": {"results": [{"iso_3166_1": "US", "release_dates": rd}]},
                                })
                                return
                        self._send(404, "application/json", b"{}")
                        return
                    if sub.startswith("/collection/"):
                        cid = int(sub[len("/collection/"):])
                        for c in cols:
                            if int(c["tmdb_id"]) == cid:
                                parts = []
                                for pid in c["parts"]:
                                    for m in movies:
                                        if int(m["tmdb_id"]) == int(pid):
                                            parts.append({
                                                "id": int(pid), "title": m["title"],
                                                "release_date": f"{int(m['year'])}-03-01",
                                                "runtime": int(m["runtime_minutes"]), "overview": m["overview"],
                                            })
                                self._send_json(200, {"id": cid, "name": c["title"], "overview": c["overview"], "parts": parts})
                                return
                        self._send(404, "application/json", b"{}")
                        return

                if p.startswith("/tvdb/"):
                    sub = p[len("/tvdb"):]
                    series_list = suite.tvdb_seed.get("series", [])
                    if sub == "/search":
                        q = (qs.get("query", [""])[0]).lower()
                        out = [
                            {"tvdb_id": str(int(s["tvdb_id"])), "name": s["title"], "year": str(int(s["year"])), "overview": s["overview"]}
                            for s in series_list if q in s["title"].lower()
                        ]
                        self._send_json(200, {"data": out})
                        return
                    if sub.startswith("/series/"):
                        segs = sub[len("/series/"):].split("/")
                        sid = int(segs[0])
                        if len(segs) >= 2 and segs[1] == "extended":
                            if sid == 371980:
                                self._send_json(200, {"data": {
                                    "id": 371980, "originalLanguage": "eng",
                                    "aliases": [
                                        {"language": "eng", "name": "Severance: Lumon's Division"},
                                        {"language": "fra", "name": "Severance FR"},
                                    ],
                                }})
                                return
                            if sid == 999888:
                                self._send_json(200, {"data": {"id": 999888, "originalLanguage": "jpn", "aliases": []}})
                                return
                            self._send_json(200, {"data": {"id": sid, "originalLanguage": "eng", "aliases": []}})
                            return
                        if sid == 999888:
                            self._send_json(200, {"data": {
                                "series": {"id": 999888, "name": "Shokugeki", "firstAired": "2015-04-04", "averageRuntime": 24},
                                "episodes": [{"id": 99988801, "seasonNumber": 1, "number": 1, "name": "The Vast Wasteland", "aired": "2015-04-04", "runtime": 24}],
                            }})
                            return
                        for s in series_list:
                            if int(s["tvdb_id"]) == sid:
                                eps = [{"id": sid * 1000, "seasonNumber": 0, "number": 1, "name": "Behind the Scenes Special", "aired": "2022-01-01", "runtime": 25}]
                                for ep in s["episodes"]:
                                    eps.append({
                                        "id": int(ep["tvdb_episode_id"]), "seasonNumber": int(ep["season_number"]),
                                        "number": int(ep["episode_number"]), "name": ep["title"],
                                        "aired": ep["air_date"], "runtime": int(ep["runtime_minutes"]),
                                    })
                                self._send_json(200, {"data": {
                                    "series": {"id": sid, "name": s["title"], "firstAired": f"{int(s['year'])}-01-01", "averageRuntime": int(s["runtime_minutes"])},
                                    "episodes": eps,
                                }})
                                return
                        self._send(404, "application/json", b"{}")
                        return

                if p == "/indexers/newznab/nzbgeek/api":
                    q = (qs.get("q", [""])[0]).lower()
                    t_param = (qs.get("t", [""])[0]).lower()
                    tmdb_id = qs.get("tmdbid", [""])[0]
                    tvdb_id = qs.get("tvdbid", [""])[0]
                    b = suite.base_url
                    if q == "" and tmdb_id == "" and tvdb_id == "" and t_param == "tvsearch":
                        xml = f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item><title>Severance.Behind.the.Scenes.S01E01.1080p.WEB-DL.x264-TRAP</title><guid>nzbgeek-severance-spinoff-trap</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="1100000000" type="application/x-nzb"/></item>
<item><title>Severance.S01E01.1080p.WEB-DL.x264-GROUP</title><guid>nzbgeek-severance-s01e01-rss</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="1100000000" type="application/x-nzb"/></item>
</channel></rss>"""
                    elif tvdb_id == "371980":
                        xml = f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item><title>Severance.Lumons.Division.S01E02.1080p.BluRay.x264-BIG</title><guid>nzbgeek-sev-s01e02-alias-big</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="1153433600" type="application/x-nzb"/></item>
<item><title>Severance.S01.E02.720p.HEVC.x265-COMPACT</title><guid>nzbgeek-sev-s01e02-dotted-compact</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="188743680" type="application/x-nzb"/></item>
<item><title>Severance.S01E02.1080p.HDTV.Castellano</title><guid>nzbgeek-sev-s01e02-spanish-dub</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="157286400" type="application/x-nzb"/></item>
<item><title>Severance.Behind.the.Scenes.S01E02.1080p.WEB-DL</title><guid>nzbgeek-sev-s01e02-spinoff</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="314572800" type="application/x-nzb"/></item>
</channel></rss>"""
                    elif tvdb_id == "999888":
                        xml = f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item><title>Shokugeki.S01E01.1080p.BluRay.Japanese.x265</title><guid>nzbgeek-shokugeki-jpn-native</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="262144000" type="application/x-nzb"/></item>
<item><title>Shokugeki.S01E01.1080p.BluRay.German.x265</title><guid>nzbgeek-shokugeki-deu-dub</guid><enclosure url="{b}/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="262144000" type="application/x-nzb"/></item>
</channel></rss>"""
                    elif tmdb_id == "27205" or "inception" in q:
                        xml = f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item><title>Inception.2010.1080p.BluRay.x264-DEAD430</title><guid>nzbgeek-inception-dead-430</guid><enclosure url="{b}/indexers/nzb/nzbgeek-inception-dead-430.nzb" length="2100000000" type="application/x-nzb"/></item>
<item><title>Inception.2010.1080p.BluRay.x264-ENCRAR</title><guid>nzbgeek-inception-enc-rar</guid><enclosure url="{b}/indexers/nzb/nzbgeek-inception-enc-rar.nzb" length="2200000000" type="application/x-nzb"/></item>
<item><title>Inception.2010.1080p.BluRay.x264-CORRUPTYENC</title><guid>nzbgeek-inception-corrupt-yenc</guid><enclosure url="{b}/indexers/nzb/nzbgeek-inception-corrupt-yenc.nzb" length="2250000000" type="application/x-nzb"/></item>
<item><title>Inception.2010.1080p.BluRay.x264-CLEANRAR</title><guid>nzbgeek-inception-clean-rar</guid><enclosure url="{b}/indexers/nzb/nzbgeek-inception-clean-rar.nzb" length="2300000000" type="application/x-nzb"/></item>
</channel></rss>"""
                    elif tmdb_id == "438631":
                        # ADV-12: Dune (2021) search includes Dune Part Two (2024) trap to assert title_mismatch
                        xml = f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item><title>Dune.Part.Two.2024.1080p.BluRay.x264-SEQTRAP</title><guid>nzbgeek-dune-sequel-trap</guid><enclosure url="{b}/indexers/nzb/nzbgeek-dune2-1080p.nzb" length="2900000000" type="application/x-nzb"/></item>
<item><title>Dune.2021.1080p.BluRay.x264-GOOD</title><guid>nzbgeek-dune1-1080p</guid><enclosure url="{b}/indexers/nzb/nzbgeek-dune2-1080p.nzb" length="2800000000" type="application/x-nzb"/></item>
</channel></rss>"""
                    else:
                        xml = f"""<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item><title>Dune.Part.Two.2024.1080p.BluRay.x264-GROUP</title><guid>nzbgeek-dune2-1080p</guid><enclosure url="{b}/indexers/nzb/nzbgeek-dune2-1080p.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="4200000000" type="application/x-nzb"/></item>
<item><title>Vida.the.Vet.S01E05.Dune.Part.Two.1080p.WEB-DL</title><guid>nzbgeek-tv-mismatch-01</guid><enclosure url="{b}/indexers/nzb/nzbgeek-dune2-1080p.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="1500000000" type="application/x-nzb"/></item>
<item><title>Dune.Part.Two.2019.1080p.WEB-DL</title><guid>nzbgeek-year-mismatch-01</guid><enclosure url="{b}/indexers/nzb/nzbgeek-dune2-1080p.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="2100000000" type="application/x-nzb"/></item>
</channel></rss>"""
                    self._send(200, "application/xml", xml.encode("utf-8"))
                    return

                nzb_routes = {
                    "/indexers/nzb/nzbgeek-dune2-1080p.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Dune"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="4096" number="1">dune2-seg1@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzbgeek-dune2-upgrade.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Dune Upgrade"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="4096" number="1">dune2-upg1@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzb-zipslip-poison.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Poison"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">zipslip-seg1@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzb-winbackslash-poison.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="WinBackslash"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">winbackslash-seg1@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzbgeek-inception-dead-430.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Dead"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">inception-dead-430@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzbgeek-inception-enc-rar.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Enc"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">inception-enc-rar@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzbgeek-inception-corrupt-yenc.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Corrupt"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">inception-corrupt@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzbgeek-inception-clean-rar.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Clean"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="4096" number="1">inception-clean-rar@newsdemon.twin</segment></segments></file></nzb>',
                    "/indexers/nzb/nzbgeek-severance-s01e01.nzb": '<?xml version="1.0" encoding="utf-8"?><nzb><file poster="obf" subject="[1/2] - &quot;Severance.S01E01.nfo&quot; yEnc 31 (1/1)"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="31" number="1">severance-s01e01-nfo@newsdemon.twin</segment></segments></file><file poster="obf" subject="[2/2] - &quot;Severance.S01E01.zip&quot; yEnc 4096 (1/2)"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="2048" number="1">severance-s01e01-p1@newsdemon.twin</segment><segment bytes="2048" number="2">severance-s01e01-p2@newsdemon.twin</segment></segments></file></nzb>',
                }
                if p in nzb_routes:
                    self._send(200, "application/x-nzb", nzb_routes[p].encode("utf-8"))
                    return

                if p == "/indexers/native/tpb/q.php":
                    self._send_json(200, [
                        {"id": "dead1", "name": "Dune.Part.Two.2024.1080p.DEAD", "info_hash": "2" * 40, "seeders": "0", "size": "3100000000"},
                        {"id": "poison1", "name": "Dune.Part.Two.2024.1080p.POISON", "info_hash": "3" * 40, "seeders": "85", "size": "2800000000", "files": ["Dune.mkv.exe"]},
                    ])
                    return

                if p == "/indexers/native/yts/list_movies.json":
                    self._send_json(200, {
                        "status": "ok",
                        "data": {"movies": [{
                            "title": "Dune", "year": 2021,
                            "torrents": [{
                                "url": f"{suite.base_url}/indexers/torrent/yts-dune1-1080p.torrent",
                                "hash": suite.bt_seeder.info_hash_hex, "quality": "1080p",
                                "type": "bluray", "seeds": 120, "size_bytes": 2950000000,
                            }],
                        }]},
                    })
                    return

                if p == "/indexers/torrent/yts-dune1-1080p.torrent":
                    self._send(200, "application/x-bittorrent", suite.bt_seeder.torrent_bytes)
                    return

                if p.startswith("/indexers/native/limetorrents"):
                    with suite.lock:
                        suite.limetorrents_hits += 1
                    self._send(200, "text/plain", b"")
                    return

                if p == "/tracker/announce":
                    peer6 = socket.inet_aton("127.0.0.1") + struct.pack(">H", suite.bt_seeder.port)
                    self._send(200, "text/plain", bencode({"interval": 60, "peers": peer6}))
                    return

                if p == "/airvpn/status":
                    if suite.fault_airvpn_503:
                        self._send(503, "application/json", b'{"error":"upstream_down"}')
                        return
                    self._send_json(200, suite.airvpn_seed)
                    return

                if p.startswith("/opensubtitles/"):
                    sub = p[len("/opensubtitles"):]
                    if sub == "/subtitles":
                        accept = self.headers.get("Accept", "")
                        if "application/json" not in accept.lower():
                            with suite.lock:
                                suite.opensubtitles_missing_accept_503 += 1
                            self._send(503, "text/plain", b"Accept: application/json required (ADV-13)")
                            return
                        with suite.lock:
                            suite.opensubtitles_requests_with_accept += 1
                        self._send_json(200, {
                            "data": [{"attributes": {"language": "en", "files": [{"file_id": 90001}]}}],
                        })
                        return
                    if sub.startswith("/files/"):
                        self._send(200, "text/plain", b"1\n00:00:01,000 --> 00:00:03,000\nSynthetic Yarrr subtitle.\n")
                        return

                if p.startswith("/jellyfin/"):
                    sub = p[len("/jellyfin"):]
                    if sub == "/Items":
                        self._send_json(200, {"Items": suite.jellyfin_seed.get("items", [])})
                        return

                if p.startswith("/trakt/"):
                    sub = p[len("/trakt"):]
                    if sub == "/sync/watchlist":
                        wl = suite.trakt_seed.get("watchlist", {})
                        out = []
                        for m in wl.get("movies", []):
                            out.append({"type": "movie", "movie": m})
                        for s in wl.get("shows", []):
                            out.append({"type": "show", "show": s})
                        self._send_json(200, out)
                        return
                    if sub.startswith("/users/") and "/lists/" in sub:
                        slug = sub.split("/lists/")[1].split("/")[0]
                        out = []
                        for cl in suite.trakt_seed.get("custom_lists", []):
                            if cl.get("slug") == slug:
                                for it in cl.get("items", []):
                                    if it.get("type") == "movie":
                                        out.append({"type": "movie", "movie": {"ids": it.get("ids", {})}})
                                    elif it.get("type") == "show":
                                        out.append({"type": "show", "show": {"ids": it.get("ids", {})}})
                        self._send_json(200, out)
                        return

                self._send(404, "application/json", b'{"error":"not_found"}')

            def do_POST(self):
                parsed = urllib.parse.urlsplit(self.path)
                p = parsed.path

                if p == "/_twin/mint-jwt":
                    body = self._read_json()
                    tok = suite.mint_jwt(
                        sub=body.get("sub", "agent-twin"),
                        scope=body.get("scope", "yarrr:read"),
                        aud=body.get("aud", "yarrr"),
                        exp_offset_s=int(body.get("exp_offset_s", 3600)),
                        nbf_offset_s=body.get("nbf_offset_s"),
                    )
                    self._send_json(200, {"token": tok})
                    return

                if p == "/tvdb/login":
                    self._send_json(200, {"data": {"token": "tvdb-twin-tok"}})
                    return

                if p == "/opensubtitles/login":
                    accept = self.headers.get("Accept", "")
                    if "application/json" not in accept.lower():
                        with suite.lock:
                            suite.opensubtitles_missing_accept_503 += 1
                        self._send(503, "text/plain", b"Accept: application/json required (ADV-13)")
                        return
                    with suite.lock:
                        suite.opensubtitles_logins += 1
                        suite.opensubtitles_requests_with_accept += 1
                    self._send_json(200, {"token": "os-twin-user-jwt", "base_url": f"{suite.base_url}/opensubtitles"})
                    return

                if p == "/opensubtitles/download":
                    accept = self.headers.get("Accept", "")
                    if "application/json" not in accept.lower():
                        with suite.lock:
                            suite.opensubtitles_missing_accept_503 += 1
                        self._send(503, "text/plain", b"Accept: application/json required (ADV-13)")
                        return
                    with suite.lock:
                        suite.opensubtitles_requests_with_accept += 1
                    self._send_json(200, {"link": f"{suite.base_url}/opensubtitles/files/90001.srt"})
                    return

                if p == "/jellyfin/Library/Media/Updated":
                    body = self._read_json()
                    with suite.lock:
                        for upd in body.get("Updates", []):
                            if "Path" in upd:
                                suite.jellyfin_notifications.append(upd["Path"])
                    self._send(204, "application/json", b"")
                    return

                if p == "/jellyfin/Library/Refresh":
                    with suite.lock:
                        suite.jellyfin_refreshes += 1
                    self._send(204, "application/json", b"")
                    return

                self._send(404, "application/json", b'{"error":"not_found"}')

            def log_message(self, fmt, *a):
                pass

        self._http = http.server.ThreadingHTTPServer(("127.0.0.1", self.http_port), Handler)
        self._http_thread = threading.Thread(target=self._http.serve_forever, daemon=True)
        self._http_thread.start()

    def close(self):
        try:
            self._http.shutdown()
            self._http.server_close()
        except Exception:
            pass
        self.nntp.close()
        self.bt_seeder.close()
