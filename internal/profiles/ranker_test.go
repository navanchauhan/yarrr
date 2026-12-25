package profiles_test

import (
	"testing"
	"time"

	"github.com/navanchauhan/yarrr/internal/domain"
	"github.com/navanchauhan/yarrr/internal/profiles"
)

func intPtr(v int) *int { return &v }

func TestHD2GBHrConformanceVectors(t *testing.T) {
	prof := domain.DefaultHD2GBHrProfile()
	const mb = int64(1024 * 1024)

	// PROF-01: Prefer Usenet over BitTorrent even if BitTorrent has higher quality or seeders
	ranked, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType:      domain.MediaTypeMovie,
		RuntimeMinutes: 166,
	}, []profiles.Candidate{
		{ReleaseID: "yts-dune2-1080p", Protocol: domain.ProtocolBitTorrent, Title: "Dune.Part.Two.2024.1080p.BluRay.YTS", SizeBytes: 2950 * mb, Seeders: intPtr(120)},
		{ReleaseID: "nzbgeek-dune2-1080p", Protocol: domain.ProtocolUsenet, Title: "Dune.Part.Two.2024.1080p.WEB-DL-GRP", SizeBytes: 4200 * mb},
	})
	if len(ranked) != 2 || ranked[0].ReleaseID != "nzbgeek-dune2-1080p" {
		t.Fatalf("PROF-01 failed: expected Usenet first, got %+v", ranked)
	}

	// PROF-02: Enforce 33.3 MB/min movies & 25.0 MB/min TV
	rMov, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 120,
	}, []profiles.Candidate{
		{ReleaseID: "over-movie", Protocol: domain.ProtocolUsenet, Title: "Movie.2024.1080p.BluRay", SizeBytes: 4200 * mb},
	})
	if len(rMov) != 0 {
		t.Fatalf("PROF-02 movie cap failed: expected 0 accepted, got %d", len(rMov))
	}
	rTV, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeSeries, RuntimeMinutes: 50,
	}, []profiles.Candidate{
		{ReleaseID: "over-tv", Protocol: domain.ProtocolUsenet, Title: "Show.S01E01.1080p.WEB-DL", SizeBytes: 1400 * mb},
	})
	if len(rTV) != 0 {
		t.Fatalf("PROF-02 TV cap failed: expected 0 accepted, got %d", len(rTV))
	}

	// PROF-03: 4K fallback ONLY when zero 1080p exists; never auto-upgrade 1080p to 4K
	only4k := []profiles.Candidate{
		{ReleaseID: "nzb-4k", Protocol: domain.ProtocolUsenet, Title: "Movie.2024.2160p.WEB-DL", SizeBytes: 3500 * mb},
	}
	rMissing, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 120,
	}, only4k)
	if len(rMissing) != 1 || rMissing[0].ReleaseID != "nzb-4k" {
		t.Fatalf("PROF-03 4K fallback for missing item failed: %+v", rMissing)
	}
	autoProf := prof
	autoProf.AutoUpgrade = true
	rNoUpg4k, _ := profiles.EvaluateAndRank(autoProf, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 120, ExistingResolution: "1080p",
	}, only4k)
	if len(rNoUpg4k) != 0 {
		t.Fatalf("PROF-03 no auto-upgrade 1080p->4K failed: %+v", rNoUpg4k)
	}

	// PROF-04: Dead seeders, poison files, fake double extension, password-protected archive
	rPoison, rej := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 166,
	}, []profiles.Candidate{
		{ReleaseID: "dead-0", Protocol: domain.ProtocolBitTorrent, Title: "Dune.2024.1080p.BluRay", SizeBytes: 3000 * mb, Seeders: intPtr(0)},
		{ReleaseID: "dead-nil", Protocol: domain.ProtocolBitTorrent, Title: "Dune.2024.1080p.BluRay", SizeBytes: 3000 * mb, Seeders: nil},
		{ReleaseID: "poison-exe", Protocol: domain.ProtocolBitTorrent, Title: "Dune.2024.1080p.BluRay", SizeBytes: 3000 * mb, Seeders: intPtr(50), Files: []string{"Dune.mkv.exe"}},
		{ReleaseID: "pw-rar", Protocol: domain.ProtocolUsenet, Title: "Dune.2024.1080p.BluRay", SizeBytes: 3000 * mb, PasswordProtected: true},
	})
	if len(rPoison) != 0 || len(rej) != 4 {
		t.Fatalf("PROF-04 failed: accepted=%d rejected=%d", len(rPoison), len(rej))
	}

	// Default auto_upgrade=false prevents replacement without manual approval
	rNoAuto, _ := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, RuntimeMinutes: 166, ExistingResolution: "1080p", ManualApproval: false,
	}, []profiles.Candidate{
		{ReleaseID: "nzb-better", Protocol: domain.ProtocolUsenet, Title: "Dune.2024.1080p.BluRay", SizeBytes: 3000 * mb},
	})
	if len(rNoAuto) != 0 {
		t.Fatalf("expected 0 when auto_upgrade=false and manual_approval=false")
	}

	// ADV-07: Movie search for Juno (2007) rejects Vida the Vet TV episode & wrong year
	rJuno, rejJuno := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, Title: "Juno", Year: 2007, RuntimeMinutes: 96,
	}, []profiles.Candidate{
		{ReleaseID: "juno-real", Protocol: domain.ProtocolUsenet, Title: "Juno.2007.1080p.BluRay.x264-GRP", SizeBytes: 1970 * mb},
		{ReleaseID: "vida-tv", Protocol: domain.ProtocolUsenet, Title: "Vida.the.Vet.S01E05.Juno.1080p.WEB-DL", SizeBytes: 500 * mb},
		{ReleaseID: "juno-wrong-yr", Protocol: domain.ProtocolUsenet, Title: "Juno.2024.1080p.WEB-DL", SizeBytes: 1800 * mb},
	})
	if len(rJuno) != 1 || rJuno[0].ReleaseID != "juno-real" || len(rejJuno) != 2 {
		t.Fatalf("ADV-07 failed: ranked=%+v rejected=%+v", rJuno, rejJuno)
	}

	// ADV-12: Exact title boundary matching rejects spin-offs/sequels sharing prefix
	rHP, rejHP := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeSeries, Title: "Harry Potter", Year: 2026, Season: 1, Episode: 1, RuntimeMinutes: 62,
	}, []profiles.Candidate{
		{ReleaseID: "hp-baking", Protocol: domain.ProtocolBitTorrent, Title: "Harry Potter Wizards of Baking S01E01 1080p HEVC x265-MeGusta", SizeBytes: 900 * mb, Seeders: intPtr(50)},
		{ReleaseID: "hp-real", Protocol: domain.ProtocolUsenet, Title: "Harry.Potter.2026.S01E01.1080p.WEB-DL.H264", SizeBytes: 1200 * mb},
	})
	if len(rHP) != 1 || rHP[0].ReleaseID != "hp-real" || len(rejHP) != 1 || rejHP[0].Reason != "title_mismatch" {
		t.Fatalf("ADV-12 TV spin-off rejection failed: ranked=%+v rejected=%+v", rHP, rejHP)
	}
	rDune, rejDune := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType: domain.MediaTypeMovie, Title: "Dune", Year: 2021, RuntimeMinutes: 155,
	}, []profiles.Candidate{
		{ReleaseID: "dune2", Protocol: domain.ProtocolUsenet, Title: "Dune.Part.Two.2024.1080p.BluRay", SizeBytes: 3000 * mb},
		{ReleaseID: "dune1", Protocol: domain.ProtocolUsenet, Title: "Dune.2021.1080p.BluRay", SizeBytes: 2800 * mb},
	})
	if len(rDune) != 1 || rDune[0].ReleaseID != "dune1" || len(rejDune) != 1 || rejDune[0].Reason != "title_mismatch" {
		t.Fatalf("ADV-12 movie sequel rejection failed: ranked=%+v rejected=%+v", rDune, rejDune)
	}
}

func TestStallTimeouts(t *testing.T) {
	prof := domain.DefaultHD2GBHrProfile()
	now := time.Now().UTC()
	metaOld := now.Add(-61 * time.Minute)
	stalled, reason := profiles.CheckStall(domain.Download{
		Protocol:          domain.ProtocolBitTorrent,
		Status:            domain.DownloadFetchingMetadata,
		MetadataStartedAt: &metaOld,
	}, prof, now)
	if !stalled || reason != "metadata_stuck" {
		t.Fatalf("expected metadata_stuck stall, got stalled=%v reason=%s", stalled, reason)
	}

	progOld := now.Add(-25 * time.Hour)
	stalled, reason = profiles.CheckStall(domain.Download{
		Protocol:       domain.ProtocolBitTorrent,
		Status:         domain.DownloadDownloading,
		LastProgressAt: &progOld,
	}, prof, now)
	if !stalled || reason != "no_progress_stall" {
		t.Fatalf("expected no_progress_stall, got stalled=%v reason=%s", stalled, reason)
	}
}

func TestSeriesAliasAndApostropheMatching_ADV18(t *testing.T) {
	prof := domain.DefaultHD2GBHrProfile()
	cands := []profiles.Candidate{
		{
			ReleaseID: "nzb-hp-alias-e2",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Harry.Potter.and.the.Philosophers.Stone.S01E02.The.Sorting.Hat.1080p.HEVC.x265-MeGusta",
			SizeBytes: 900 * 1024 * 1024,
		},
		{
			ReleaseID: "nzb-hp-spinoff-e2",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Harry.Potter.Wizards.of.Baking.S01E02.1080p.HEVC.x265-MeGusta",
			SizeBytes: 900 * 1024 * 1024,
		},
	}
	ranked, rejected := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType:       domain.MediaTypeSeries,
		Title:           "Harry Potter",
		AlternateTitles: []string{"Harry Potter and the Philosopher's Stone"},
		Year:            2026,
		Season:          1,
		Episode:         2,
		RuntimeMinutes:  60,
	}, cands)
	if len(ranked) != 1 || ranked[0].ReleaseID != "nzb-hp-alias-e2" {
		t.Fatalf("ADV-18 expected alias match accepted, got ranked=%+v rejected=%+v", ranked, rejected)
	}
	if len(rejected) != 1 || rejected[0].ReleaseID != "nzb-hp-spinoff-e2" || rejected[0].Reason != "title_mismatch" {
		t.Fatalf("ADV-18 expected spin-off still rejected as title_mismatch, got rejected=%+v", rejected)
	}
}

func TestDottedEpisodeForeignRejectAndPreferSmallest_ADV19_ADV20(t *testing.T) {
	prof := domain.DefaultHD2GBHrProfile()
	prof.PrimaryResolution = "720p"
	prof.FallbackResolutions = []string{"1080p"}
	prof.Extensions.PreferSmallest = true

	cands := []profiles.Candidate{
		{
			ReleaseID: "nzb-large-1080",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Community.S02E01.1080p.BluRay.x264-GROUP",
			SizeBytes: 500 * 1024 * 1024,
		},
		{
			ReleaseID: "nzb-tiny-720",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Community.S02E01.720p.HEVC.x265-MeGusta",
			SizeBytes: 180 * 1024 * 1024,
		},
		{
			ReleaseID: "nzb-mid-1080",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Community.S02E01.1080p.HEVC.x265-MeGusta",
			SizeBytes: 310 * 1024 * 1024,
		},
		{
			ReleaseID: "nzb-spanish",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Community.S02E01.1080p.HDTV.Castellano",
			SizeBytes: 150 * 1024 * 1024,
		},
		{
			ReleaseID: "nzb-dotted-dual",
			Protocol:  domain.ProtocolUsenet,
			Title:     "Community.S02.E01.720p.WEB-DL.DUAL.ENG.SPA",
			SizeBytes: 220 * 1024 * 1024,
		},
	}
	ranked, rejected := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType:      domain.MediaTypeSeries,
		Title:          "Community",
		Year:           2009,
		Season:         2,
		Episode:        1,
		RuntimeMinutes: 25,
	}, cands)
	if len(ranked) != 4 || ranked[0].ReleaseID != "nzb-tiny-720" || ranked[1].ReleaseID != "nzb-dotted-dual" {
		t.Fatalf("ADV-19/20 unexpected ranking: ranked=%+v rejected=%+v", ranked, rejected)
	}
	if len(rejected) != 1 || rejected[0].ReleaseID != "nzb-spanish" || rejected[0].Reason != "foreign_language" {
		t.Fatalf("ADV-19 expected Spanish release rejected as foreign_language, got %+v", rejected)
	}
}

func TestOriginalLanguageAudioPolicy_RULING09_ADV21(t *testing.T) {
	prof := domain.DefaultHD2GBHrProfile()

	// 1. Japanese anime: native Japanese accepted; German third-party dub rejected!
	jpRanked, jpRej := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType:        domain.MediaTypeSeries,
		Title:            "Food Wars",
		OriginalLanguage: "jpn",
		Season:           1,
		Episode:          1,
		RuntimeMinutes:   24,
	}, []profiles.Candidate{
		{ReleaseID: "jp-native", Protocol: domain.ProtocolUsenet, Title: "Food.Wars.S01E01.1080p.BluRay.Japanese.x265", SizeBytes: 250 * 1024 * 1024},
		{ReleaseID: "jp-german-dub", Protocol: domain.ProtocolUsenet, Title: "Food.Wars.S01E01.1080p.BluRay.German.x265", SizeBytes: 250 * 1024 * 1024},
	})
	if len(jpRanked) != 1 || jpRanked[0].ReleaseID != "jp-native" {
		t.Fatalf("ADV-21 expected native Japanese accepted, got ranked=%+v rej=%+v", jpRanked, jpRej)
	}
	if len(jpRej) != 1 || jpRej[0].ReleaseID != "jp-german-dub" || jpRej[0].Reason != "foreign_language" {
		t.Fatalf("ADV-21 expected German dub on Japanese show rejected, got %+v", jpRej)
	}

	// 2. Spanish original: native Castellano accepted!
	esRanked, esRej := profiles.EvaluateAndRank(prof, profiles.RankRequest{
		MediaType:        domain.MediaTypeSeries,
		Title:            "Money Heist",
		OriginalLanguage: "es",
		Season:           1,
		Episode:          1,
		RuntimeMinutes:   50,
	}, []profiles.Candidate{
		{ReleaseID: "es-native", Protocol: domain.ProtocolUsenet, Title: "Money.Heist.S01E01.1080p.WEB-DL.Castellano", SizeBytes: 600 * 1024 * 1024},
	})
	if len(esRanked) != 1 || esRanked[0].ReleaseID != "es-native" {
		t.Fatalf("ADV-21 expected Castellano accepted on Spanish-original show, got ranked=%+v rej=%+v", esRanked, esRej)
	}
}
