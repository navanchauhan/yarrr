package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

type twinState struct {
	mu                   sync.Mutex
	baseURL              string
	seedsDir             string
	tmdbSeed             map[string]any
	tvdbSeed             map[string]any
	airvpnSeed           map[string]any
	opensubtitlesSeed    map[string]any
	jellyfinSeed         map[string]any
	traktSeed            map[string]any
	jellyfinNotified     []string
	jellyfinRefreshes    int
	limetorrentsHits     atomic.Int64
	opensubtitlesLogins  atomic.Int64
	faultAirVPN503       atomic.Bool
	rsaPriv              *rsa.PrivateKey
	seederClient         *torrent.Client
	seederPeerIP         net.IP
	seederPeerPort       int
	dune1TorrentBytes    []byte
	dune1InfoHashHex     string
}

func loadJSONFile(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

func makeZIPBytes(entries map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func selfSignedServerTLS() (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}, nil
}

func (st *twinState) startBitTorrentTwin(tmpDir, trackerURL string) error {
	srcDir := filepath.Join(tmpDir, "Dune.2021.1080p.BluRay.YTS")
	files := map[string][]byte{
		"README.txt":                         []byte("YTS Twin Seeder\n"),
		"Dune.2021.1080p.BluRay.YTS.mp4":     bytes.Repeat([]byte("DUNE-1-TWIN-VIDEO-STREAM-"), 4096),
		"Sample.mp4":                         bytes.Repeat([]byte("SAMPLE-CLIP-"), 2048),
	}
	for rel, data := range files {
		p := filepath.Join(srcDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
	}

	info := metainfo.Info{PieceLength: 16384}
	if err := info.BuildFromFilePath(srcDir); err != nil {
		return err
	}
	infoBytes, err := bencode.Marshal(info)
	if err != nil {
		return err
	}
	mi := metainfo.MetaInfo{
		Announce:  trackerURL,
		InfoBytes: infoBytes,
	}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		return err
	}
	st.dune1TorrentBytes = buf.Bytes()
	st.dune1InfoHashHex = strings.ToLower(mi.HashInfoBytes().HexString())

	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = filepath.Dir(srcDir)
	cfg.Seed = true
	cfg.NoDHT = true
	cfg.DisableUTP = true
	cfg.NoDefaultPortForwarding = true
	cfg.DisableWebtorrent = true
	cfg.DisableIPv6 = true
	cfg.SetListenAddr("127.0.0.1:0")
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		return err
	}
	t, err := cl.AddTorrent(&mi)
	if err != nil {
		cl.Close()
		return err
	}
	<-t.GotInfo()
	t.VerifyData()

	st.seederClient = cl
	addr := cl.ListenAddrs()[0].(*net.TCPAddr)
	st.seederPeerIP = net.ParseIP("127.0.0.1").To4()
	st.seederPeerPort = addr.Port
	return nil
}

func main() {
	httpAddr := flag.String("http", "127.0.0.1:19100", "HTTP bind address for stateful twin services")
	nntpAddr := flag.String("nntp", "127.0.0.1:19563", "TLS NNTP bind address for NewsDemon twin")
	seedsDir := flag.String("seeds", ".spec/twins/seeds", "path to .spec/twins/seeds directory")
	flag.Parse()

	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	st := &twinState{
		baseURL:  "http://" + *httpAddr,
		seedsDir: *seedsDir,
		rsaPriv:  priv,
	}
	for dst, name := range map[*map[string]any]string{
		&st.tmdbSeed:          "tmdb.seed.json",
		&st.tvdbSeed:          "tvdb.seed.json",
		&st.airvpnSeed:        "airvpn.seed.json",
		&st.opensubtitlesSeed: "opensubtitles.seed.json",
		&st.jellyfinSeed:      "jellyfin.seed.json",
		&st.traktSeed:         "trakt.seed.json",
	} {
		doc, err := loadJSONFile(filepath.Join(*seedsDir, name))
		if err != nil {
			fmt.Fprintf(os.Stderr, "load seed %s: %v\n", name, err)
			os.Exit(1)
		}
		*dst = doc
	}

	tmpDir, err := os.MkdirTemp("", "yarrr-twins-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpDir)

	if err := st.startBitTorrentTwin(tmpDir, st.baseURL+"/tracker/announce"); err != nil {
		fmt.Fprintf(os.Stderr, "start bt twin: %v\n", err)
		os.Exit(1)
	}
	defer st.seederClient.Close()

	// Start NewsDemon-style TLS NNTP twin serving real yEnc-encoded ZIP fixtures
	cleanZIP, err := makeZIPBytes(map[string][]byte{
		"Dune.Part.Two.2024.1080p.BluRay.mkv": bytes.Repeat([]byte("DUNE-PART-TWO-USENET-VIDEO-"), 2048),
	})
	if err != nil {
		panic(err)
	}
	slipZIP, err := makeZIPBytes(map[string][]byte{
		"../../../etc/evil.mkv": []byte("zip-slip-attack"),
	})
	if err != nil {
		panic(err)
	}
	cleanRAR := buildStoreRAR5(map[string][]byte{
		"Inception.2010.1080p.BluRay.mkv": bytes.Repeat([]byte("INCEPTION-RAR5-USENET-VIDEO-"), 2048),
	})
	sevZIP, err := makeZIPBytes(map[string][]byte{
		"Severance.S01E01.1080p.WEB-DL.mkv": bytes.Repeat([]byte("SEVERANCE-S01E01-RSS-VIDEO-"), 2048),
	})
	if err != nil {
		panic(err)
	}
	encRAR := buildEncryptedRAR5()
	sevMid := int64(len(sevZIP) / 2)
	sevNFO := []byte("Severance S01E01 NFO companion\n")
	// ADV-17: Corrupt yEnc article (bad pcrc32=deadbeef) to verify par2_unrepairable blocklist + auto-failover.
	corruptYEnc := []byte("=ybegin part=1 total=1 line=128 size=16 name=Inception.Corrupt.rar\r\n=ypart begin=1 end=16\r\ncorrupt-bytes!!!\r\n=yend size=16 part=1 pcrc32=deadbeef\r\n")
	articles := map[string][]byte{
		"dune2-seg1@newsdemon.twin":          encodeYEnc("Dune.Part.Two.2024.zip", cleanZIP),
		"zipslip-seg1@newsdemon.twin":        encodeYEnc("Evil.zip", slipZIP),
		"inception-enc-rar@newsdemon.twin":   encodeYEnc("Inception.2010.Encrypted.rar", encRAR),
		"inception-corrupt@newsdemon.twin":   corruptYEnc,
		"inception-clean-rar@newsdemon.twin": encodeYEnc("Inception.2010.Clean.rar", cleanRAR),
		// ADV-14 + ADV-16: Multi-file obfuscated NZB where BOTH files share identical yEnc name="tt49i0pr7xd1dqw"
		// while their real filenames live in quoted NZB <file subject="..."> attributes.
		"severance-s01e01-nfo@newsdemon.twin": encodeYEnc("tt49i0pr7xd1dqw", sevNFO),
		"severance-s01e01-p1@newsdemon.twin":  encodeYEncPart("tt49i0pr7xd1dqw", sevZIP, 1, 2, 1, sevMid),
		"severance-s01e01-p2@newsdemon.twin":  encodeYEncPart("tt49i0pr7xd1dqw", sevZIP, 2, 2, sevMid+1, int64(len(sevZIP))),
	}
	srvTLS, err := selfSignedServerTLS()
	if err != nil {
		panic(err)
	}
	nntpLn, err := tls.Listen("tcp", *nntpAddr, srvTLS)
	if err != nil {
		fmt.Fprintf(os.Stderr, "nntp tls listen: %v\n", err)
		os.Exit(1)
	}
	defer nntpLn.Close()
	go func() { _ = serveMockNNTP(nntpLn, "twinuser", "twinpass", articles) }()

	mux := http.NewServeMux()
	st.registerRoutes(mux)

	httpSrv := &http.Server{Addr: *httpAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = httpSrv.Close()
	}()

	fmt.Printf("yarrr-twins ready http=%s nntp_tls=%s bt_seeder=127.0.0.1:%d dune1_ih=%s\n",
		st.baseURL, nntpLn.Addr().String(), st.seederPeerPort, st.dune1InfoHashHex)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "http error: %v\n", err)
		os.Exit(1)
	}
}

func (st *twinState) registerRoutes(mux *http.ServeMux) {
	// Control plane: /_twin/state, /_twin/reset, /_twin/fault, /_twin/mint-jwt
	mux.HandleFunc("/_twin/state", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		notified := append([]string(nil), st.jellyfinNotified...)
		refreshes := st.jellyfinRefreshes
		st.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jellyfin_notifications": notified,
			"jellyfin_refreshes":     refreshes,
			"limetorrents_hits":      st.limetorrentsHits.Load(),
			"opensubtitles_logins":   st.opensubtitlesLogins.Load(),
			"dune1_info_hash":        st.dune1InfoHashHex,
			"bt_seeder_port":         st.seederPeerPort,
		})
	})
	mux.HandleFunc("/_twin/reset", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.jellyfinNotified = nil
		st.jellyfinRefreshes = 0
		st.mu.Unlock()
		st.limetorrentsHits.Store(0)
		st.faultAirVPN503.Store(false)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/_twin/fault", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AirVPN503 bool `json:"airvpn_503"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		st.faultAirVPN503.Store(body.AirVPN503)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/_twin/mint-jwt", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Sub   string `json:"sub"`
			Scope string `json:"scope"`
			Aud   string `json:"aud"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Sub == "" {
			body.Sub = "agent-twin"
		}
		if body.Aud == "" {
			body.Aud = "yarrr"
		}
		hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "twin-k1"})
		clm, _ := json.Marshal(map[string]any{
			"iss": st.baseURL + "/pocketid", "sub": body.Sub, "aud": body.Aud,
			"exp": time.Now().Add(time.Hour).Unix(), "scope": body.Scope,
		})
		in := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(clm)
		sum := sha256.Sum256([]byte(in))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, st.rsaPriv, crypto.SHA256, sum[:])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"token": in + "." + base64.RawURLEncoding.EncodeToString(sig)})
	})

	// Pocket ID OIDC twin
	mux.HandleFunc("/pocketid/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":   st.baseURL + "/pocketid",
			"jwks_uri": st.baseURL + "/pocketid/.well-known/jwks.json",
		})
	})
	mux.HandleFunc("/pocketid/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		eBytes := big.NewInt(int64(st.rsaPriv.PublicKey.E)).Bytes()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA", "kid": "twin-k1", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(st.rsaPriv.PublicKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(eBytes),
			}},
		})
	})

	// TMDB twin (served directly from tmdb.seed.json)
	mux.HandleFunc("/tmdb/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/tmdb")
		movies, _ := st.tmdbSeed["movies"].([]any)
		cols, _ := st.tmdbSeed["collections"].([]any)
		switch {
		case p == "/search/movie":
			q := strings.ToLower(r.URL.Query().Get("query"))
			var res []map[string]any
			for _, raw := range movies {
				m := raw.(map[string]any)
				if strings.Contains(strings.ToLower(m["title"].(string)), q) {
					res = append(res, map[string]any{"id": int(m["tmdb_id"].(float64)), "title": m["title"], "release_date": fmt.Sprintf("%d-01-01", int(m["year"].(float64))), "overview": m["overview"]})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": res})
		case p == "/search/collection":
			var res []map[string]any
			for _, raw := range cols {
				c := raw.(map[string]any)
				res = append(res, map[string]any{"id": int(c["tmdb_id"].(float64)), "name": c["title"], "overview": c["overview"]})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": res})
		case strings.HasPrefix(p, "/movie/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(p, "/movie/"))
			for _, raw := range movies {
				m := raw.(map[string]any)
				if int(m["tmdb_id"].(float64)) == id {
					inCin, _ := m["in_cinemas_date"].(string)
					digRel, _ := m["digital_release_date"].(string)
					physRel, _ := m["physical_release_date"].(string)
					if inCin == "" {
						inCin = fmt.Sprintf("%d-03-01", int(m["year"].(float64)))
					}
					var rdItems []map[string]any
					if inCin != "" {
						rdItems = append(rdItems, map[string]any{"type": 3, "release_date": inCin + "T00:00:00.000Z"})
					}
					if digRel != "" {
						rdItems = append(rdItems, map[string]any{"type": 4, "release_date": digRel + "T00:00:00.000Z"})
					}
					if physRel != "" {
						rdItems = append(rdItems, map[string]any{"type": 5, "release_date": physRel + "T00:00:00.000Z"})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"id": id, "imdb_id": m["imdb_id"], "title": m["title"],
						"release_date":          inCin,
						"in_cinemas_date":       inCin,
						"digital_release_date":  digRel,
						"physical_release_date": physRel,
						"runtime":               int(m["runtime_minutes"].(float64)),
						"overview":              m["overview"],
						"release_dates": map[string]any{
							"results": []map[string]any{{
								"iso_3166_1":    "US",
								"release_dates": rdItems,
							}},
						},
					})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		case strings.HasPrefix(p, "/collection/"):
			id, _ := strconv.Atoi(strings.TrimPrefix(p, "/collection/"))
			for _, raw := range cols {
				c := raw.(map[string]any)
				if int(c["tmdb_id"].(float64)) == id {
					var parts []map[string]any
					for _, pidRaw := range c["parts"].([]any) {
						pid := int(pidRaw.(float64))
						for _, mraw := range movies {
							m := mraw.(map[string]any)
							if int(m["tmdb_id"].(float64)) == pid {
								parts = append(parts, map[string]any{
									"id": pid, "title": m["title"],
									"release_date": fmt.Sprintf("%d-03-01", int(m["year"].(float64))),
									"runtime":      int(m["runtime_minutes"].(float64)),
									"overview":     m["overview"],
								})
							}
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": c["title"], "overview": c["overview"], "parts": parts})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// TVDB twin (served directly from tvdb.seed.json)
	mux.HandleFunc("/tvdb/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/tvdb")
		if p == "/login" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"token": "tvdb-twin-tok"}})
			return
		}
		seriesList, _ := st.tvdbSeed["series"].([]any)
		if p == "/search" {
			q := strings.ToLower(r.URL.Query().Get("query"))
			var out []map[string]any
			for _, raw := range seriesList {
				s := raw.(map[string]any)
				if strings.Contains(strings.ToLower(s["title"].(string)), q) {
					out = append(out, map[string]any{
						"tvdb_id": fmt.Sprintf("%d", int(s["tvdb_id"].(float64))),
						"name":    s["title"], "year": fmt.Sprintf("%d", int(s["year"].(float64))), "overview": s["overview"],
					})
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
			return
		}
		if strings.HasPrefix(p, "/series/") {
			segs := strings.Split(strings.TrimPrefix(p, "/series/"), "/")
			id, _ := strconv.Atoi(segs[0])
			// ADV-18 & ADV-21: TVDB v4 /series/{id}/extended returning official aliases and originalLanguage.
			if len(segs) >= 2 && segs[1] == "extended" {
				if id == 371980 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": map[string]any{
							"id":               371980,
							"originalLanguage": "eng",
							"aliases": []map[string]any{
								{"language": "eng", "name": "Severance: Lumon's Division"},
								{"language": "fra", "name": "Severance FR"},
							},
						},
					})
					return
				}
				if id == 999888 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": map[string]any{
							"id":               999888,
							"originalLanguage": "jpn",
							"aliases":          []map[string]any{},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"id": id, "originalLanguage": "eng", "aliases": []map[string]any{}},
				})
				return
			}
			// ADV-21: Synthetic Japanese-original anime series for native-audio + English-subs black-box test.
			if id == 999888 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"series": map[string]any{
							"id": 999888, "name": "Shokugeki", "firstAired": "2015-04-04", "averageRuntime": 24,
						},
						"episodes": []map[string]any{{
							"id": 99988801, "seasonNumber": 1, "number": 1,
							"name": "The Vast Wasteland", "aired": "2015-04-04", "runtime": 24,
						}},
					},
				})
				return
			}
			for _, raw := range seriesList {
				s := raw.(map[string]any)
				if int(s["tvdb_id"].(float64)) == id {
					var eps []map[string]any
					// Include a real-world Season 0 Special so ADV-10 verifies Season 0 defaults unmonitored.
					eps = append(eps, map[string]any{
						"id": id*1000 + 0, "seasonNumber": 0, "number": 1,
						"name": "Behind the Scenes Special", "aired": "2022-01-01", "runtime": 25,
					})
					for _, eraw := range s["episodes"].([]any) {
						ep := eraw.(map[string]any)
						eps = append(eps, map[string]any{
							"id": int(ep["tvdb_episode_id"].(float64)), "seasonNumber": int(ep["season_number"].(float64)),
							"number": int(ep["episode_number"].(float64)), "name": ep["title"],
							"aired": ep["air_date"], "runtime": int(ep["runtime_minutes"].(float64)),
						})
					}
					// Mirror real TVDB v4 nested data.series wire shape (ADV-10).
					_ = json.NewEncoder(w).Encode(map[string]any{
						"data": map[string]any{
							"series": map[string]any{
								"id": id, "name": s["title"], "firstAired": fmt.Sprintf("%d-01-01", int(s["year"].(float64))),
								"averageRuntime": int(s["runtime_minutes"].(float64)),
							},
							"episodes": eps,
						},
					})
					return
				}
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})

	// Indexers twin (NZBgeek Newznab + NZB payloads, native TPB, native YTS + .torrent, disabled LimeTorrents)
	mux.HandleFunc("/indexers/newznab/nzbgeek/api", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		q := strings.ToLower(r.URL.Query().Get("q"))
		tParam := strings.ToLower(r.URL.Query().Get("t"))
		tmdbID := r.URL.Query().Get("tmdbid")
		tvdbID := r.URL.Query().Get("tvdbid")
		// Query-less True RSS Sync feed (PIPE-RSS-SYNC-01)
		if q == "" && tmdbID == "" && tvdbID == "" && tParam == "tvsearch" {
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item>
  <title>Severance.Behind.the.Scenes.S01E01.1080p.WEB-DL.x264-TRAP</title>
  <guid>nzbgeek-severance-spinoff-trap</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="1100000000" type="application/x-nzb"/>
</item>
<item>
  <title>Severance.S01E01.1080p.WEB-DL.x264-GROUP</title>
  <guid>nzbgeek-severance-s01e01-rss</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="1100000000" type="application/x-nzb"/>
</item>
</channel></rss>`, st.baseURL, st.baseURL)
			return
		}
		if tvdbID == "371980" {
			// ADV-18, ADV-19, ADV-20, ADV-21: Alias+apostrophe, dotted S01.E02, prefer_smallest, foreign_language, spin-off.
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item>
  <title>Severance.Lumons.Division.S01E02.1080p.BluRay.x264-BIG</title>
  <guid>nzbgeek-sev-s01e02-alias-big</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="1153433600" type="application/x-nzb"/>
</item>
<item>
  <title>Severance.S01.E02.720p.HEVC.x265-COMPACT</title>
  <guid>nzbgeek-sev-s01e02-dotted-compact</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="188743680" type="application/x-nzb"/>
</item>
<item>
  <title>Severance.S01E02.1080p.HDTV.Castellano</title>
  <guid>nzbgeek-sev-s01e02-spanish-dub</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="157286400" type="application/x-nzb"/>
</item>
<item>
  <title>Severance.Behind.the.Scenes.S01E02.1080p.WEB-DL</title>
  <guid>nzbgeek-sev-s01e02-spinoff</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="314572800" type="application/x-nzb"/>
</item>
</channel></rss>`, st.baseURL, st.baseURL, st.baseURL, st.baseURL)
			return
		}
		if tvdbID == "999888" {
			// ADV-21: Japanese-original series accepts native Japanese, rejects third-party German dub.
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item>
  <title>Shokugeki.S01E01.1080p.BluRay.Japanese.x265</title>
  <guid>nzbgeek-shokugeki-jpn-native</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="262144000" type="application/x-nzb"/>
</item>
<item>
  <title>Shokugeki.S01E01.1080p.BluRay.German.x265</title>
  <guid>nzbgeek-shokugeki-deu-dub</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-severance-s01e01.nzb" length="262144000" type="application/x-nzb"/>
</item>
</channel></rss>`, st.baseURL, st.baseURL)
			return
		}
		if tmdbID == "27205" || strings.Contains(q, "inception") {
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item>
  <title>Inception.2010.1080p.BluRay.x264-DEAD430</title>
  <guid>nzbgeek-inception-dead-430</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-inception-dead-430.nzb" length="2100000000" type="application/x-nzb"/>
</item>
<item>
  <title>Inception.2010.1080p.BluRay.x264-ENCRAR</title>
  <guid>nzbgeek-inception-enc-rar</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-inception-enc-rar.nzb" length="2200000000" type="application/x-nzb"/>
</item>
<item>
  <title>Inception.2010.1080p.BluRay.x264-CORRUPTYENC</title>
  <guid>nzbgeek-inception-corrupt-yenc</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-inception-corrupt-yenc.nzb" length="2250000000" type="application/x-nzb"/>
</item>
<item>
  <title>Inception.2010.1080p.BluRay.x264-CLEANRAR</title>
  <guid>nzbgeek-inception-clean-rar</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-inception-clean-rar.nzb" length="2300000000" type="application/x-nzb"/>
</item>
</channel></rss>`, st.baseURL, st.baseURL, st.baseURL, st.baseURL)
			return
		}
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
<item>
  <title>Dune.Part.Two.2024.1080p.BluRay.x264-GROUP</title>
  <guid>nzbgeek-dune2-1080p</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-dune2-1080p.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="4200000000" type="application/x-nzb"/>
</item>
<item>
  <title>Vida.the.Vet.S01E05.Dune.Part.Two.1080p.WEB-DL</title>
  <guid>nzbgeek-tv-mismatch-01</guid>
  <enclosure url="%s/indexers/nzb/nzbgeek-dune2-1080p.nzb?apikey=CANARY-NZBGEEK-SECRET-999" length="1500000000" type="application/x-nzb"/>
</item>
</channel></rss>`, st.baseURL, st.baseURL)
	})
	mux.HandleFunc("/indexers/nzb/nzbgeek-dune2-1080p.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Dune"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="4096" number="1">dune2-seg1@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/nzb/nzb-zipslip-poison.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Poison"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">zipslip-seg1@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/nzb/nzbgeek-inception-dead-430.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Dead"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">inception-dead-430@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/nzb/nzbgeek-inception-enc-rar.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Enc"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">inception-enc-rar@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/nzb/nzbgeek-inception-corrupt-yenc.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Corrupt"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="1024" number="1">inception-corrupt@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/nzb/nzbgeek-inception-clean-rar.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="twin" subject="Inception Clean"><groups><group>alt.binaries.movies</group></groups><segments><segment bytes="4096" number="1">inception-clean-rar@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/nzb/nzbgeek-severance-s01e01.nzb", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-nzb")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="utf-8"?><nzb><file poster="obf" subject="[1/2] - &quot;Severance.S01E01.nfo&quot; yEnc 31 (1/1)"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="31" number="1">severance-s01e01-nfo@newsdemon.twin</segment></segments></file><file poster="obf" subject="[2/2] - &quot;Severance.S01E01.zip&quot; yEnc 4096 (1/2)"><groups><group>alt.binaries.tv</group></groups><segments><segment bytes="2048" number="1">severance-s01e01-p1@newsdemon.twin</segment><segment bytes="2048" number="2">severance-s01e01-p2@newsdemon.twin</segment></segments></file></nzb>`))
	})
	mux.HandleFunc("/indexers/native/tpb/q.php", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"dead1","name":"Dune.Part.Two.2024.1080p.DEAD","info_hash":"2222222222222222222222222222222222222222","seeders":"0","size":"3100000000"},{"id":"poison1","name":"Dune.Part.Two.2024.1080p.POISON","info_hash":"3333333333333333333333333333333333333333","seeders":"85","size":"2800000000","files":["Dune.mkv.exe"]}]`))
	})
	mux.HandleFunc("/indexers/native/yts/list_movies.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"data": map[string]any{
				"movies": []map[string]any{{
					"title": "Dune", "year": 2021,
					"torrents": []map[string]any{{
						"url":        st.baseURL + "/indexers/torrent/yts-dune1-1080p.torrent",
						"hash":       st.dune1InfoHashHex,
						"quality":    "1080p",
						"type":       "bluray",
						"seeds":      120,
						"size_bytes": 2950000000,
					}},
				}},
			},
		})
	})
	mux.HandleFunc("/indexers/torrent/yts-dune1-1080p.torrent", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(st.dune1TorrentBytes)
	})
	mux.HandleFunc("/indexers/native/limetorrents", func(w http.ResponseWriter, r *http.Request) {
		st.limetorrentsHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	// Compact BEP-3 HTTP BitTorrent tracker returning our live anacrolix seeder peer!
	mux.HandleFunc("/tracker/announce", func(w http.ResponseWriter, r *http.Request) {
		var peer [6]byte
		copy(peer[0:4], st.seederPeerIP)
		binary.BigEndian.PutUint16(peer[4:6], uint16(st.seederPeerPort))
		raw, _ := bencode.Marshal(map[string]any{
			"interval": 60,
			"peers":    string(peer[:]),
		})
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(raw)
	})

	// AirVPN twin
	mux.HandleFunc("/airvpn/status", func(w http.ResponseWriter, r *http.Request) {
		if st.faultAirVPN503.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st.airvpnSeed)
	})

	// OpenSubtitles twin (supports POST /login + /subtitles + /download + .srt)
	mux.HandleFunc("/opensubtitles/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/opensubtitles")
		switch p {
		case "/login":
			st.opensubtitlesLogins.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "os-user-jwt-twin"})
		case "/subtitles":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"attributes": map[string]any{
						"language":           "en",
						"foreign_parts_only": false,
						"hearing_impaired":   false,
						"files":              []map[string]any{{"file_id": 90001}},
					},
				}},
			})
		case "/download":
			// Mirror live OpenSubtitles REST API v1 behavior (ADV-13): omitting Accept returns 503.
			if strings.TrimSpace(r.Header.Get("Accept")) == "" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"link": st.baseURL + "/opensubtitles/files/90001.srt"})
		case "/files/90001.srt":
			_, _ = w.Write([]byte("1\n00:00:01,000 --> 00:00:03,500\nPower over spice is power over all.\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Stateful Jellyfin twin (tracks every /Library/Media/Updated path!)
	mux.HandleFunc("/jellyfin/", func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/jellyfin")
		switch p {
		case "/Library/Media/Updated":
			var body struct {
				Updates []struct {
					Path string `json:"Path"`
				} `json:"Updates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			st.mu.Lock()
			for _, u := range body.Updates {
				st.jellyfinNotified = append(st.jellyfinNotified, u.Path)
			}
			st.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Library/Refresh":
			st.mu.Lock()
			st.jellyfinRefreshes++
			st.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/Items":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{
					"Id": "jf-item-inception", "Name": "Inception", "Type": "Movie",
					"Path": "/media/movies/Inception (2010)/Inception.2010.1080p.mkv",
				}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Trakt twin
	mux.HandleFunc("/trakt/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/trakt")
		if p == "/sync/watchlist" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"type": "movie", "movie": map[string]any{"title": "Dune: Part Two", "year": 2024, "ids": map[string]any{"tmdb": 693134}}},
				{"type": "show", "show": map[string]any{"title": "Severance", "year": 2022, "ids": map[string]any{"tvdb": 371980}}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
}
