package telegram

import (
	"testing"

	"homenode/services/home-api/internal/aniliberty"
	"homenode/services/home-api/internal/store"
	"homenode/services/home-api/internal/transmission"
)

func TestLatestEpisodeUsesHighestOrdinal(t *testing.T) {
	episodes := []aniliberty.Episode{
		{ID: "e2", Ordinal: 2, Name: "Вторая"},
		{ID: "e1", Ordinal: 1, Name: "Первая"},
		{ID: "e25", Ordinal: 2.5, Name: "Спецвыпуск"},
	}
	got, ok := latestEpisode(episodes)
	if !ok || got.ID != "e25" || got.Ordinal != 2.5 {
		t.Fatalf("latest episode = %#v, ok=%v", got, ok)
	}
	if _, ok := latestEpisode(nil); ok {
		t.Fatal("empty episode list should have no latest episode")
	}
}

func TestSelectAnimeTorrentPrefers1080pAndActiveSeeders(t *testing.T) {
	torrents := []aniliberty.Torrent{
		{ID: 1, Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:1111111111111111111111111111111111111111", Seeders: 200, Quality: struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}{Value: "720p", Description: "720p"}},
		{ID: 2, Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:2222222222222222222222222222222222222222", Seeders: 10, Quality: struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}{Value: "1080p", Description: "1080p"}},
		{ID: 3, Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:3333333333333333333333333333333333333333", Seeders: 50, Size: 100, Quality: struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}{Value: "1080p", Description: "1080p"}},
		{ID: 4, Label: "Series [1-3]", Magnet: "magnet:?xt=urn:btih:4444444444444444444444444444444444444444", Seeders: 999, Quality: struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}{Value: "1080p", Description: "1080p"}},
		{ID: 5, Label: "Series [3]", Magnet: "", Seeders: 999, Quality: struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}{Value: "1080p", Description: "1080p"}},
	}
	got, ok := selectAnimeTorrent(torrents, 3)
	if !ok || got.ID != 3 {
		t.Fatalf("selected torrent = %#v, ok=%v", got, ok)
	}
	if _, ok := selectAnimeTorrent(torrents, 4); ok {
		t.Fatal("should not choose a torrent without an exact matching episode")
	}
	if torrentIncludesEpisode("Series [1-3]", 3) {
		t.Fatal("season pack must not be selected for automatic single-episode updates")
	}
}

func TestSelectAnimeTorrentRejectsMismatchedAPIHash(t *testing.T) {
	torrent := aniliberty.Torrent{ID: 10, Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	if _, ok := selectAnimeTorrent([]aniliberty.Torrent{torrent}, 3); ok {
		t.Fatal("torrent whose API hash differs from its magnet must be rejected")
	}
}

func TestSelectAnimeTorrentPrefersEfficientSmallerEncodeAtSameResolution(t *testing.T) {
	makeTorrent := func(id int64, hash, codec string, size int64) aniliberty.Torrent {
		item := aniliberty.Torrent{ID: id, Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:" + hash, Size: size}
		item.Quality.Value = "1080p"
		item.Codec.Value = codec
		return item
	}
	torrents := []aniliberty.Torrent{
		makeTorrent(1, "1111111111111111111111111111111111111111", "H264", 1_500_000_000),
		makeTorrent(2, "2222222222222222222222222222222222222222", "HEVC", 235_000_000),
	}
	got, ok := selectAnimeTorrent(torrents, 3)
	if !ok || got.ID != 2 {
		t.Fatalf("selected torrent = %#v, %v; want the compact HEVC encode", got, ok)
	}
}

func TestAnimeEpisodeOffersOnlyExactSingleEpisodeTorrents(t *testing.T) {
	makeTorrent := func(id int64, label, hash string, size int64) aniliberty.Torrent {
		item := aniliberty.Torrent{ID: id, Label: label, Magnet: "magnet:?xt=urn:btih:" + hash, Size: size, Seeders: 8}
		item.Quality.Value = "1080p"
		item.Codec.Value = "HEVC"
		return item
	}
	choices := selectAnimeTorrentChoices([]aniliberty.Torrent{
		makeTorrent(1, "Show [1-3]", "1111111111111111111111111111111111111111", 700),
		makeTorrent(2, "Show [3]", "2222222222222222222222222222222222222222", 300),
		makeTorrent(3, "Show [3]", "3333333333333333333333333333333333333333", 250),
	}, 3, 3)
	if len(choices) != 2 {
		t.Fatalf("choices = %#v; want only two exact single-episode torrents", choices)
	}
	if choices[0].ID != 3 || choices[1].ID != 2 {
		t.Fatalf("choices order = %#v; want smaller encode first", choices)
	}
}

func TestNewestDownloadsFirstAndStateLabels(t *testing.T) {
	items := []transmission.Torrent{
		{ID: 1, AddedDate: 10, Status: 0, PercentDone: 0.5},
		{ID: 2, AddedDate: 30, Status: 4, PercentDone: 0.25},
		{ID: 3, AddedDate: 20, Status: 6, PercentDone: 1},
	}
	ordered := newestDownloadsFirst(items)
	if ordered[0].ID != 2 || ordered[1].ID != 3 || ordered[2].ID != 1 {
		t.Fatalf("download order = %#v; want newest first", ordered)
	}
	if downloadStateLabel(ordered[0]) != "скачивается" || downloadStateLabel(ordered[1]) != "готово" || downloadStateLabel(ordered[2]) != "на паузе" {
		t.Fatalf("unexpected state labels: %q, %q, %q", downloadStateLabel(ordered[0]), downloadStateLabel(ordered[1]), downloadStateLabel(ordered[2]))
	}
}

func TestDownloadListPageSizeShowsAdditionalPages(t *testing.T) {
	if downloadListPageSize != 8 {
		t.Fatalf("page size = %d, want 8 so every download is reachable by pagination", downloadListPageSize)
	}
	pageCount := (17 + downloadListPageSize - 1) / downloadListPageSize
	if pageCount != 3 {
		t.Fatalf("page count for 17 tasks = %d, want 3", pageCount)
	}
}

func TestPinnedAnimeTorrentUsesExactHashInsteadOfAnotherCandidate(t *testing.T) {
	torrents := []aniliberty.Torrent{
		{ID: 10, Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{ID: 11, Label: "Series [3]", Magnet: "magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	}
	got, ok := selectAnimeTorrentByHash(torrents, 3, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if !ok || got.ID != 11 {
		t.Fatalf("pinned torrent = %#v, %v", got, ok)
	}
	if _, ok := selectAnimeTorrentByHash(torrents, 3, "cccccccccccccccccccccccccccccccccccccccc"); ok {
		t.Fatal("must not fall back to a different torrent hash")
	}
}

func TestEpisodeFilePresentOnlyRetriesWhenEpisodeFilenameIsKnown(t *testing.T) {
	files := []libraryFile{{Name: "Show_[01].mkv"}, {Name: "Show_[02].mkv"}}
	if present, known := episodeFilePresent(files, 2); !present || !known {
		t.Fatalf("existing episode detection = %v, %v", present, known)
	}
	if present, known := episodeFilePresent(files, 3); present || !known {
		t.Fatalf("missing episode detection = %v, %v", present, known)
	}
	if present, known := episodeFilePresent([]libraryFile{{Name: "episode-three.mkv"}}, 3); present || known {
		t.Fatalf("unrecognized filenames should not trigger retry = %v, %v", present, known)
	}
}

func TestSplitCommand(t *testing.T) {
	command, argument := splitCommand("/search@HomeNodeBot Провожающая Фрирен")
	if command != "/search" || argument != "Провожающая Фрирен" {
		t.Fatalf("unexpected command=%q argument=%q", command, argument)
	}
}

func TestShortPreservesUnicode(t *testing.T) {
	if got := short("Провожающая в последний путь Фрирен", 12); got != "Провожающая…" {
		t.Fatalf("unexpected short title: %q", got)
	}
}

func TestClassifyCompletedDownloadStopsWithoutTrackerError(t *testing.T) {
	previous := store.TelegramDownloadState{PercentDone: 0.9}
	item := transmission.Torrent{ID: 7, PercentDone: 1, Status: 6, ErrorString: "Tracker HTTP response 404 (Not Found)"}
	completed, failed, shouldStop := classifyDownload(previous, true, item)
	if !completed || failed || !shouldStop {
		t.Fatalf("unexpected actions: completed=%v failed=%v stop=%v", completed, failed, shouldStop)
	}
}

func TestClassifyIncompleteDownloadLocalErrorOnce(t *testing.T) {
	previous := store.TelegramDownloadState{PercentDone: 0.4}
	item := transmission.Torrent{ID: 8, PercentDone: 0.5, Status: 4, Error: 3, ErrorString: "disk error"}
	completed, failed, shouldStop := classifyDownload(previous, true, item)
	if completed || !failed || shouldStop {
		t.Fatalf("unexpected actions: completed=%v failed=%v stop=%v", completed, failed, shouldStop)
	}
	previous.Error = 3
	item.ErrorString = "permission denied"
	_, failed, _ = classifyDownload(previous, true, item)
	if failed {
		t.Fatal("changing local-error text must not trigger repeated notification")
	}
}

func TestClassifyTrackerErrorsWithoutNotification(t *testing.T) {
	previous := store.TelegramDownloadState{PercentDone: 0.4, Error: 2, ErrorString: "tracker timeout"}
	item := transmission.Torrent{ID: 8, PercentDone: 0.5, Status: 4, Error: 2, ErrorString: "tracker HTTP 503"}
	_, failed, _ := classifyDownload(previous, true, item)
	if failed {
		t.Fatal("tracker errors must not be reported as local download failures")
	}
}
