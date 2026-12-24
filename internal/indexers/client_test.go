package indexers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/indexers"
)

func TestAggregatorNativeTPBYTSNewznabAndDisabledLimeTorrents(t *testing.T) {
	var limeHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/newznab":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/">
  <channel>
    <item>
      <title>Dune.Part.Two.2024.1080p.BluRay-GRP</title>
      <guid>nzb-1</guid>
      <enclosure url="http://local/dl/nzb-1?t=get&amp;id=1&amp;apikey=SUPER_SECRET_NZBGEEK_KEY" length="4200000000" type="application/x-nzb"/>
    </item>
  </channel>
</rss>`))
		case "/tpb/q.php":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":"55","name":"Dune.Part.Two.2024.1080p.WEB-DL","info_hash":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA","seeders":"42","size":"3100000000"}]`))
		case "/yts/list_movies.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","data":{"movies":[{"title":"Dune Part Two","year":2024,"torrents":[{"hash":"BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB","quality":"1080p","type":"bluray","seeds":120,"size_bytes":2950000000}]}]}}`))
		case "/limetorrents":
			limeHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	agg := indexers.NewAggregator(srv.Client(), nil)
	list := []domain.Indexer{
		{ID: "idx-nzbgeek", Name: "NZBgeek", Kind: "newznab", Protocol: domain.ProtocolUsenet, Enabled: true, BaseURL: srv.URL + "/newznab", TimeoutMS: 5000},
		{ID: "idx-tpb", Name: "TPB", Kind: "native_tpb", Protocol: domain.ProtocolBitTorrent, Enabled: true, BaseURL: srv.URL + "/tpb", TimeoutMS: 5000},
		{ID: "idx-yts", Name: "YTS", Kind: "native_yts", Protocol: domain.ProtocolBitTorrent, Enabled: true, BaseURL: srv.URL + "/yts", TimeoutMS: 5000},
		{ID: "idx-limetorrents", Name: "LimeTorrents", Kind: "native_limetorrents", Protocol: domain.ProtocolBitTorrent, Enabled: false, BaseURL: srv.URL + "/limetorrents", TimeoutMS: 5000},
	}

	cands, errs := agg.SearchAll(context.Background(), list, indexers.SearchQuery{Query: "Dune Part Two", MediaType: domain.MediaTypeMovie})
	if len(errs) != 0 {
		t.Fatalf("unexpected indexer errors: %v", errs)
	}
	if len(cands) != 3 {
		t.Fatalf("expected 3 candidates (NZBgeek + TPB + YTS), got %d: %+v", len(cands), cands)
	}
	if limeHits.Load() != 0 {
		t.Fatalf("disabled LimeTorrents indexer should NEVER be queried")
	}
	// ADV-05: Assert NZBgeek API key was stripped from DownloadURL
	for _, c := range cands {
		if c.IndexerID == "idx-nzbgeek" && c.DownloadURL != "http://local/dl/nzb-1?id=1&t=get" {
			t.Fatalf("ADV-05 API key leaked in DownloadURL: %q", c.DownloadURL)
		}
	}
}
