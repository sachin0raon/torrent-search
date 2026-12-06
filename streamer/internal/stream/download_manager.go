package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	metainfo "github.com/anacrolix/torrent/metainfo"
	qbt "github.com/autobrr/go-qbittorrent"
)

// Sentinel errors returned by DownloadManager, mapped to HTTP status codes by
// download_handlers.go.
var (
	ErrDownloadInvalidMagnet   = errors.New("download: invalid magnet")
	ErrDownloadMetadataTimeout = errors.New("download: timed out fetching torrent metadata")
	ErrDownloadNotFound        = errors.New("download: torrent not found")
	ErrDownloadInvalidURL      = errors.New("download: invalid or unsupported URL")
	ErrDownloadFetchTorrent    = errors.New("download: failed to fetch .torrent file")
)

// DiskSpaceInfo describes total, free, and used space for the download directory.
type DiskSpaceInfo struct {
	TotalBytes uint64 `json:"totalBytes"`
	FreeBytes  uint64 `json:"freeBytes"`
	UsedBytes  uint64 `json:"usedBytes"`
}

// DownloadInfo describes one torrent tracked by the download manager, for the
// list/detail API responses.
type DownloadInfo struct {
	Hash       string  `json:"hash"`
	Name       string  `json:"name"`
	State      string  `json:"state"`
	Progress   float64 `json:"progress"`
	DlSpeed    int64   `json:"dlspeed"`
	Downloaded int64   `json:"downloaded"`
	// Size is qBittorrent's own "size", the total of only the *selected*
	// files — not the whole torrent (that's qBittorrent's separate
	// "total_size", which this manager never reads). Progress is computed
	// against this same selected-only total, so a season pack with 2 of 10
	// episodes picked reads 100% once those 2 finish, same as SelectedFiles/
	// TotalFiles below existing to make that legible in the UI instead of
	// silently implying the whole pack is done.
	Size int64 `json:"size"`
	// ETA is qBittorrent's estimate in seconds; it uses a large sentinel
	// value (qBittorrent's own "8640000" convention) for "unknown/infinite,"
	// which callers should treat as no estimate rather than 100 days.
	ETA int64 `json:"eta"`
	// SelectedFiles/TotalFiles let the Downloads UI show "N of M files"
	// alongside Progress, since Progress/Size alone can't distinguish "the
	// whole pack finished" from "only the files I picked finished." Zero
	// TotalFiles means the count is unavailable (e.g. a transient failure
	// fetching qBittorrent's file list) rather than "zero files."
	SelectedFiles int                `json:"selectedFiles"`
	TotalFiles    int                `json:"totalFiles"`
	Files         []DownloadFileInfo `json:"files,omitempty"`
}

// DownloadFileInfo describes one file within a download-manager torrent.
type DownloadFileInfo struct {
	Index      int    `json:"index"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	Downloaded int64  `json:"downloaded"`
	// Selected reflects qBittorrent's own per-file priority (priority > 0),
	// not a separate record we keep ourselves — see the package doc on
	// DownloadManager for why.
	Selected bool `json:"selected"`
}

// DownloadManager talks to qBittorrent on behalf of the persistent
// download-manager feature (docs/STREAMING.md §6). Unlike Manager (the
// streaming path), it holds no session state of its own — qBittorrent is the
// sole source of truth, queried live on every call, so the download list
// survives a streamer restart for free (§6.2 Assumption #2).
type DownloadManager struct {
	api          qbtAPI
	remoteRoot   string
	downloadDir  string
	category     string
	pollInterval time.Duration
	trackers     TrackerProvider // optional; nil means no extra trackers

	// unselectedTimeout and now back PurgeUnselected's idle sweep (Decision
	// #26) — see StartGC.
	unselectedTimeout time.Duration
	now               func() time.Time // injectable clock for tests

	stopGC chan struct{}
	// gcCancel cancels the context passed to an in-flight PurgeUnselected
	// sweep. Set by StartGC (nil if it was never called); Close invokes it so
	// a slow sweep (many torrents, each API call individually bounded by
	// apiTimeout) can't make shutdown block for the sweep's full remaining
	// duration — each call fails fast once its context is cancelled instead.
	gcCancel context.CancelFunc
	wg       sync.WaitGroup
}

// NewDownloadManager builds a DownloadManager backed by a running qBittorrent
// instance. It logs in and validates downloadDir is a readable local
// directory (same fail-fast posture as NewQBitClient), but deliberately does
// NOT purge category on startup (Decision #22) — downloads must survive a
// streamer restart, the opposite lifecycle of the streaming engine's own
// category.
func NewDownloadManager(host, user, pass, remoteRoot, downloadDir, category string, pollInterval, unselectedTimeout time.Duration) (*DownloadManager, error) {
	api := qbt.NewClient(qbt.Config{Host: host, Username: user, Password: pass, Timeout: 10})
	return newDownloadManagerWithAPI(api, remoteRoot, downloadDir, category, pollInterval, unselectedTimeout)
}

// newDownloadManagerWithAPI holds the fail-fast startup logic against the
// qbtAPI interface rather than the concrete *qbt.Client, so it's unit-testable
// with a fake — no live qBittorrent instance needed.
func newDownloadManagerWithAPI(api qbtAPI, remoteRoot, downloadDir, category string, pollInterval, unselectedTimeout time.Duration) (*DownloadManager, error) {
	loginCtx, cancel := context.WithTimeout(context.Background(), apiTimeout)
	defer cancel()
	if err := api.LoginCtx(loginCtx); err != nil {
		return nil, fmt.Errorf("download: login: %w", err)
	}

	info, err := os.Stat(downloadDir)
	if err != nil {
		return nil, fmt.Errorf("download: STREAM_QBIT_DOWNLOAD_DIR %q: %w", downloadDir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("download: STREAM_QBIT_DOWNLOAD_DIR %q is not a directory", downloadDir)
	}

	return &DownloadManager{
		api:               api,
		remoteRoot:        remoteRoot,
		downloadDir:       downloadDir,
		category:          category,
		pollInterval:      pollInterval,
		unselectedTimeout: unselectedTimeout,
		now:               time.Now,
		stopGC:            make(chan struct{}),
	}, nil
}

// SetClock overrides the clock used for the unselected-timeout check (tests only).
func (m *DownloadManager) SetClock(now func() time.Time) { m.now = now }

// SetTrackerProvider attaches a source of extra trackers, applied to each newly
// added download to widen peer discovery.
func (m *DownloadManager) SetTrackerProvider(p TrackerProvider) { m.trackers = p }

// StartGC launches the background sweep that removes torrents no file has
// ever been selected for (PurgeUnselected), every interval. The context
// handed to each sweep is cancelled by Close, not left as
// context.Background() — PurgeUnselected can make several sequential,
// apiTimeout-bounded API calls per torrent, and without this, Close could
// block for the sweep's entire remaining duration instead of returning
// promptly on shutdown.
func (m *DownloadManager) StartGC(interval time.Duration) {
	gcCtx, cancel := context.WithCancel(context.Background())
	m.gcCancel = cancel
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-m.stopGC:
				return
			case <-ticker.C:
				if _, err := m.PurgeUnselected(gcCtx); err != nil && gcCtx.Err() == nil {
					log.Printf("streamer: download purge-unselected sweep: %v", err)
				}
			}
		}
	}()
}

// Close stops the GC loop, cancelling any in-flight sweep so it unblocks
// promptly instead of running to completion, then waits for the goroutine to
// exit. Safe to call even if StartGC was never invoked.
func (m *DownloadManager) Close() {
	close(m.stopGC)
	if m.gcCancel != nil {
		m.gcCancel()
	}
	m.wg.Wait()
}

// PurgeUnselected removes any category-tagged torrent that was added at
// least unselectedTimeout ago and still has no file selected — e.g. a user
// opened the file picker to see what's in a magnet and then never picked
// anything (§6 Decision #26). A torrent whose metadata never arrived (so it
// has no files at all yet) is vacuously "nothing selected" and is swept the
// same way, which also cleans up dead/unreachable magnets. A torrent with
// at least one selected file is a real, intentional download and is never
// touched here, regardless of age. Returns the hashes it removed (for
// logging and tests).
func (m *DownloadManager) PurgeUnselected(ctx context.Context) ([]string, error) {
	listCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	torrents, err := m.api.GetTorrentsCtx(listCtx, qbt.TorrentFilterOptions{Filter: qbt.TorrentFilterAll, Category: m.category})
	cancel()
	if err != nil {
		return nil, fmt.Errorf("download: purge-unselected list: %w", err)
	}

	cutoff := m.now().Add(-m.unselectedTimeout).Unix()
	var removed []string
	for _, t := range torrents {
		if ctx.Err() != nil {
			// Cancelled mid-sweep (Close, during shutdown) — stop touching
			// more torrents rather than let every remaining one fail its API
			// calls one at a time before the loop naturally ends.
			break
		}
		if t.AddedOn > cutoff {
			continue // not old enough yet
		}

		filesCtx, cancel := context.WithTimeout(ctx, apiTimeout)
		files, err := m.api.GetFilesInformationCtx(filesCtx, t.Hash)
		cancel()
		if err != nil {
			// Transient failure — leave it for the next tick rather than risk
			// deleting something we couldn't actually verify was unselected.
			log.Printf("streamer: download purge-unselected check hash=%.8s: %v (skipping this tick)", t.Hash, err)
			continue
		}
		if hasSelectedFile(files) {
			continue
		}

		delCtx, cancel2 := context.WithTimeout(ctx, apiTimeout)
		err = m.api.DeleteTorrentsCtx(delCtx, []string{t.Hash}, true)
		cancel2()
		if err != nil {
			log.Printf("streamer: download purge-unselected delete hash=%.8s: %v", t.Hash, err)
			continue
		}
		log.Printf("streamer: download purge-unselected removed hash=%.8s name=%q (never selected)", t.Hash, t.Name)
		removed = append(removed, t.Hash)
	}
	return removed, nil
}

// hasSelectedFile reports whether any file has been promoted above priority
// 0. nil/empty (metadata not yet arrived) counts as "nothing selected."
func hasSelectedFile(files *qbt.TorrentFiles) bool {
	if files == nil {
		return false
	}
	for _, f := range *files {
		if f.Priority > 0 {
			return true
		}
	}
	return false
}

// AddTorrent adds a torrent from a magnet URI or an http(s) URL pointing to a
// .torrent file. It blocks (bounded by ctx) until the torrent's metadata is
// available in qBittorrent. When autoStart is false it zeroes every file's
// download priority so that nothing downloads until an explicit SelectFiles
// call (the original file-picker flow). When autoStart is true it leaves
// qBittorrent's default priority (1 = normal) on all files so downloading
// begins immediately without a separate SelectFiles step.
//
// For http(s) links the streamer fetches the .torrent payload itself —
// bounded by ctx — and uploads the bytes via AddTorrentFromMemoryCtx, then
// derives the infohash from the parsed metainfo so the subsequent polling
// loop can look the torrent up by hash. A magnet URI is handled with the
// original AddTorrentFromUrlCtx path.
//
// clientID additionally tags the torrent with the requesting browser's ID;
// see the original AddTorrent doc comment above for the full scoping rationale.
func (m *DownloadManager) AddTorrent(ctx context.Context, link, clientID string, autoStart bool) (DownloadInfo, error) {
	link = strings.TrimSpace(link)

	var hash string
	var addErr error

	opts := map[string]string{
		"category":           m.category,
		"sequentialDownload": "true",
		"firstLastPiecePrio": "true",
	}
	if clientID != "" {
		opts["tags"] = clientID
	}

	switch {
	case strings.HasPrefix(link, "magnet:"):
		clean := sanitizeMagnet(link)
		hash, addErr = parseMagnetInfohash(clean)
		if addErr != nil {
			return DownloadInfo{}, ErrDownloadInvalidMagnet
		}

		// A season pack's magnet may already be tracked — qBittorrent rejects
		// re-adding a hash it already knows with HTTP 409 ("conflicts detected").
		checkCtx, cancel := context.WithTimeout(ctx, apiTimeout)
		existing, err := m.api.GetTorrentsCtx(checkCtx, qbt.TorrentFilterOptions{Filter: qbt.TorrentFilterAll, Hashes: []string{hash}})
		cancel()
		alreadyTracked := err == nil && len(existing) > 0

		if !alreadyTracked {
			addCtx, addCancel := context.WithTimeout(ctx, apiTimeout)
			_, addErr = m.api.AddTorrentFromUrlCtx(addCtx, clean, opts)
			addCancel()
			if addErr != nil {
				return DownloadInfo{}, fmt.Errorf("download: add torrent: %w", addErr)
			}
		} else if clientID != "" {
			// Additive — a second browser picking from an already-downloading
			// pack just gains visibility, it doesn't restart it.
			tagCtx, tagCancel := context.WithTimeout(ctx, apiTimeout)
			if err := m.api.AddTagsCtx(tagCtx, []string{hash}, clientID); err != nil {
				log.Printf("streamer: download add tag hash=%.8s: %v (torrent still usable, just unscoped)", hash, err)
			}
			tagCancel()
		}

		m.addTrackers(ctx, hash)

		// Already-tracked torrents skip the zero-all-priorities step.
		poll := m.choosePoll(autoStart, alreadyTracked)
		if info, ready := poll(ctx, hash); ready {
			return info, nil
		}
		return m.pollLoop(ctx, hash, poll)

	case strings.HasPrefix(link, "http://"), strings.HasPrefix(link, "https://"):
		buf, h, err := m.fetchTorrentFile(ctx, link)
		if err != nil {
			return DownloadInfo{}, err
		}
		hash = h

		// Check for existing before adding (same 409-avoidance as magnet path).
		checkCtx, cancel := context.WithTimeout(ctx, apiTimeout)
		existing, err := m.api.GetTorrentsCtx(checkCtx, qbt.TorrentFilterOptions{Filter: qbt.TorrentFilterAll, Hashes: []string{hash}})
		cancel()
		alreadyTracked := err == nil && len(existing) > 0

		if !alreadyTracked {
			addCtx, addCancel := context.WithTimeout(ctx, apiTimeout)
			_, addErr = m.api.AddTorrentFromMemoryCtx(addCtx, buf, opts)
			addCancel()
			if addErr != nil {
				return DownloadInfo{}, fmt.Errorf("download: add torrent from file: %w", addErr)
			}
		} else if clientID != "" {
			tagCtx, tagCancel := context.WithTimeout(ctx, apiTimeout)
			if err := m.api.AddTagsCtx(tagCtx, []string{hash}, clientID); err != nil {
				log.Printf("streamer: download add tag hash=%.8s: %v (torrent still usable, just unscoped)", hash, err)
			}
			tagCancel()
		}

		m.addTrackers(ctx, hash)

		poll := m.choosePoll(autoStart, alreadyTracked)
		if info, ready := poll(ctx, hash); ready {
			return info, nil
		}
		return m.pollLoop(ctx, hash, poll)

	default:
		return DownloadInfo{}, ErrDownloadInvalidURL
	}
}

// addTrackers merges the configured public tracker lists into a download,
// best-effort — same posture as the streaming engine's tracker augmentation.
func (m *DownloadManager) addTrackers(ctx context.Context, hash string) {
	if m.trackers == nil || hash == "" {
		return
	}
	tiers := m.trackers.Tiers()
	if len(tiers) == 0 {
		return
	}
	urls := make([]string, 0, len(tiers))
	for _, tier := range tiers {
		urls = append(urls, tier...)
	}
	addCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := m.api.AddTrackersCtx(addCtx, hash, strings.Join(urls, "\n")); err != nil {
		log.Printf("streamer: download add trackers hash=%.8s: %v", hash, err)
	}
}

// fetchTorrentFile downloads the .torrent payload at url (bounded by ctx) and
// returns the raw bytes together with the lowercase-hex SHA1 infohash derived
// from the parsed metainfo. A 4 MiB body limit guards against runaway responses.
func (m *DownloadManager) fetchTorrentFile(ctx context.Context, url string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: build request: %v", ErrDownloadFetchTorrent, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrDownloadFetchTorrent, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("%w: server returned %s", ErrDownloadFetchTorrent, resp.Status)
	}
	const maxSize = 4 << 20 // 4 MiB
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxSize))
	if err != nil {
		return nil, "", fmt.Errorf("%w: read body: %v", ErrDownloadFetchTorrent, err)
	}
	mi, err := metainfo.Load(bytes.NewReader(buf))
	if err != nil {
		return nil, "", fmt.Errorf("%w: parse metainfo: %v", ErrDownloadFetchTorrent, err)
	}
	hash := mi.HashInfoBytes().HexString()
	if hash == "" {
		return nil, "", fmt.Errorf("%w: empty infohash", ErrDownloadFetchTorrent)
	}
	return buf, hash, nil
}

// choosePoll returns the appropriate polling function given whether we want
// auto-start and whether the torrent was already tracked.
func (m *DownloadManager) choosePoll(autoStart, alreadyTracked bool) func(context.Context, string) (DownloadInfo, bool) {
	if alreadyTracked {
		// Never re-zero already-downloading files.
		return m.pollExistingOnce
	}
	if autoStart {
		// Skip zeroing — qBittorrent's default priority=1 starts all files.
		return m.pollMetadataAutoStart
	}
	return m.pollMetadataOnce
}

// pollLoop is the shared ticker loop for AddTorrent after the initial
// synchronous poll fails — extracted so both the magnet and URL branches
// share identical loop logic without duplication.
func (m *DownloadManager) pollLoop(ctx context.Context, hash string, poll func(context.Context, string) (DownloadInfo, bool)) (DownloadInfo, error) {
	ticker := time.NewTicker(m.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return DownloadInfo{}, ErrDownloadMetadataTimeout
		case <-ticker.C:
			if info, ready := poll(ctx, hash); ready {
				return info, nil
			}
		}
	}
}

// fetchReadyMetadata checks whether hash's metadata (piece count + file list)
// is available yet, returning it if so. API errors are treated as transient —
// AddTorrent's outer ctx deadline remains the sole give-up point, consistent
// with the streaming engine's metadata poller (Decision #15).
func (m *DownloadManager) fetchReadyMetadata(ctx context.Context, hash string) (qbt.TorrentProperties, qbt.TorrentFiles, bool) {
	propsCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	props, err := m.api.GetTorrentPropertiesCtx(propsCtx, hash)
	cancel()
	if err != nil || props.PiecesNum <= 0 {
		return qbt.TorrentProperties{}, nil, false
	}

	filesCtx, cancel2 := context.WithTimeout(ctx, apiTimeout)
	files, err := m.api.GetFilesInformationCtx(filesCtx, hash)
	cancel2()
	if err != nil || files == nil || len(*files) == 0 {
		return qbt.TorrentProperties{}, nil, false
	}
	return props, *files, true
}

// pollMetadataOnce is fetchReadyMetadata for a freshly-added torrent: once
// metadata is available it zeroes every file's priority and returns the ready
// DownloadInfo — nothing downloads until an explicit SelectFiles call.
func (m *DownloadManager) pollMetadataOnce(ctx context.Context, hash string) (DownloadInfo, bool) {
	props, files, ready := m.fetchReadyMetadata(ctx, hash)
	if !ready {
		return DownloadInfo{}, false
	}

	ids := make([]string, len(files))
	for i := range files {
		ids[i] = strconv.Itoa(i)
	}
	zeroCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	_ = m.api.SetFilePriorityCtx(zeroCtx, hash, strings.Join(ids, "|"), 0)
	cancel()

	return DownloadInfo{
		Hash:  hash,
		Name:  props.Name,
		Files: buildDownloadFiles(files),
	}, true
}

// pollMetadataAutoStart is like pollMetadataOnce but skips the zero-priority
// step — qBittorrent's default (priority 1 = normal) is left intact so all
// files begin downloading immediately without a SelectFiles call.
func (m *DownloadManager) pollMetadataAutoStart(ctx context.Context, hash string) (DownloadInfo, bool) {
	props, files, ready := m.fetchReadyMetadata(ctx, hash)
	if !ready {
		return DownloadInfo{}, false
	}
	return DownloadInfo{
		Hash:  hash,
		Name:  props.Name,
		Files: buildDownloadFiles(files),
	}, true
}

// pollExistingOnce is fetchReadyMetadata for a torrent AddTorrent found
// already tracked (e.g. a second file picked from the same season-pack
// magnet). Unlike pollMetadataOnce it never touches file priorities — the
// pack may already have files selected and downloading from an earlier
// SelectFiles call, and zeroing them here would silently stop that download.
func (m *DownloadManager) pollExistingOnce(ctx context.Context, hash string) (DownloadInfo, bool) {
	props, files, ready := m.fetchReadyMetadata(ctx, hash)
	if !ready {
		return DownloadInfo{}, false
	}
	return DownloadInfo{
		Hash:  hash,
		Name:  props.Name,
		Files: buildDownloadFiles(files),
	}, true
}

// SelectFiles promotes the given file indices to normal download priority.
// Additive, not exclusive: unlike the streaming engine's PrioritizeFile
// (Decision #6/#14), selecting more files never demotes ones already
// selected — season-pack downloads can pick several files at once with no
// deferred-demotion/refcounting machinery needed (§6.2 Assumption #7).
func (m *DownloadManager) SelectFiles(ctx context.Context, hash string, indices []int, clientID string) error {
	if hash == "" {
		return ErrDownloadNotFound
	}
	if err := m.verifyOwnership(ctx, hash, clientID); err != nil {
		return err
	}
	if len(indices) == 0 {
		return nil
	}
	ids := make([]string, len(indices))
	for i, idx := range indices {
		ids[i] = strconv.Itoa(idx)
	}
	selCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := m.api.SetFilePriorityCtx(selCtx, hash, strings.Join(ids, "|"), 1); err != nil {
		return fmt.Errorf("download: select files: %w", err)
	}
	return nil
}

// verifyOwnership confirms hash is both category- and clientID-tagged before
// a mutating call (Pause/Resume/Delete/SelectFiles) acts on it, returning
// ErrDownloadNotFound otherwise — a hash isn't secret (it's visible in every
// player/download link), so without this a browser that merely learned
// another session's hash could still act on it directly even though List
// itself is scoped. An empty clientID (header not sent) skips the tag check,
// same graceful no-scoping fallback as List/Get.
func (m *DownloadManager) verifyOwnership(ctx context.Context, hash, clientID string) error {
	checkCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	torrents, err := m.api.GetTorrentsCtx(checkCtx, qbt.TorrentFilterOptions{Filter: qbt.TorrentFilterAll, Hashes: []string{hash}, Tag: clientID})
	cancel()
	if err != nil {
		return fmt.Errorf("download: verify ownership: %w", err)
	}
	if len(torrents) == 0 {
		return ErrDownloadNotFound
	}
	return nil
}

// List returns every torrent tagged with this manager's category — the live
// qBittorrent state backing the Downloads UI's list view. Full per-file
// bodies stay Get's job (Files is left unset here), but each torrent's
// selected/total file counts are fetched too — one extra, bounded qBittorrent
// call per torrent, run concurrently so wall time stays ~apiTimeout
// regardless of how many torrents are listed — because without them the UI
// has no way to show "N of M files" next to a season pack's progress (see
// DownloadInfo's doc comment on why Progress/Size alone can't say that). This
// app's realistic scale (a handful of concurrent downloads on a self-hosted
// instance) is why the extra per-torrent round trip is worth it here, unlike
// PurgeUnselected's sequential sweep where correctness under a slow/failing
// call mattered more than latency.
//
// DiskSpace queries the filesystem for free and total storage bytes on downloadDir.
func (m *DownloadManager) DiskSpace() (DiskSpaceInfo, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(m.downloadDir, &stat); err != nil {
		return DiskSpaceInfo{}, fmt.Errorf("download: statfs %q: %w", m.downloadDir, err)
	}
	bsize := uint64(stat.Bsize)
	total := stat.Blocks * bsize
	free := stat.Bavail * bsize
	var used uint64
	if total > free {
		used = total - free
	}
	return DiskSpaceInfo{
		TotalBytes: total,
		FreeBytes:  free,
		UsedBytes:  used,
	}, nil
}

// clientID additionally scopes the list to torrents tagged with that
// browser's ID (see AddTorrent) — an empty clientID (header not sent) falls
// back to the unscoped, category-wide list.
func (m *DownloadManager) List(ctx context.Context, clientID string) ([]DownloadInfo, error) {
	listCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	torrents, err := m.api.GetTorrentsCtx(listCtx, qbt.TorrentFilterOptions{Filter: qbt.TorrentFilterAll, Category: m.category, Tag: clientID})
	if err != nil {
		return nil, fmt.Errorf("download: list: %w", err)
	}
	// Most recently added first — qBittorrent's own list order isn't
	// guaranteed to reflect add order, and the Downloads UI wants the
	// torrent you just started at the top rather than buried under older
	// entries.
	sort.Slice(torrents, func(i, j int) bool { return torrents[i].AddedOn > torrents[j].AddedOn })
	out := make([]DownloadInfo, len(torrents))
	var wg sync.WaitGroup
	for i, t := range torrents {
		out[i] = DownloadInfo{
			Hash:       t.Hash,
			Name:       t.Name,
			State:      string(t.State),
			Progress:   t.Progress,
			DlSpeed:    t.DlSpeed,
			Downloaded: t.Downloaded,
			Size:       t.Size,
			ETA:        t.ETA,
		}

		// Each goroutine only ever writes its own index i — distinct memory,
		// so no data race despite no mutex — and wg.Wait() below establishes
		// the happens-before needed for this goroutine's writes to be visible
		// once we return out.
		wg.Add(1)
		go func(i int, hash string) {
			defer wg.Done()
			filesCtx, cancel := context.WithTimeout(ctx, apiTimeout)
			files, err := m.api.GetFilesInformationCtx(filesCtx, hash)
			cancel()
			if err != nil || files == nil {
				// Transient failure or metadata not yet arrived — leave
				// SelectedFiles/TotalFiles at their zero value ("count
				// unavailable"), same non-fatal posture as Get's own
				// files-fetch degradation below.
				return
			}
			out[i].SelectedFiles, out[i].TotalFiles = countFileSelection(*files)
		}(i, t.Hash)
	}
	wg.Wait()
	return out, nil
}

// countFileSelection reports how many of files have been promoted above
// priority 0 (selected) out of the total file count.
func countFileSelection(files qbt.TorrentFiles) (selected, total int) {
	total = len(files)
	for _, f := range files {
		if f.Priority > 0 {
			selected++
		}
	}
	return selected, total
}

// Get returns one torrent's detail, including per-file progress and
// selection state, for the Downloads UI's expanded/completed view. If the
// torrent-level lookup succeeds but the file-list call fails (a transient
// qBittorrent blip, not a sign the torrent is gone — it was just found),
// Get degrades gracefully and returns the torrent info with Files unset
// rather than failing the whole call: this is the polled detail endpoint,
// so a one-off files-fetch error shouldn't turn a working progress display
// into an error state.
func (m *DownloadManager) Get(ctx context.Context, hash, clientID string) (DownloadInfo, error) {
	if hash == "" {
		return DownloadInfo{}, ErrDownloadNotFound
	}
	listCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	torrents, err := m.api.GetTorrentsCtx(listCtx, qbt.TorrentFilterOptions{Filter: qbt.TorrentFilterAll, Hashes: []string{hash}, Tag: clientID})
	cancel()
	if err != nil {
		return DownloadInfo{}, fmt.Errorf("download: get: %w", err)
	}
	if len(torrents) == 0 {
		return DownloadInfo{}, ErrDownloadNotFound
	}
	t := torrents[0]

	info := DownloadInfo{
		Hash:       t.Hash,
		Name:       t.Name,
		State:      string(t.State),
		Progress:   t.Progress,
		DlSpeed:    t.DlSpeed,
		Downloaded: t.Downloaded,
		Size:       t.Size,
		ETA:        t.ETA,
	}

	filesCtx, cancel2 := context.WithTimeout(ctx, apiTimeout)
	files, err := m.api.GetFilesInformationCtx(filesCtx, hash)
	cancel2()
	if err != nil {
		log.Printf("streamer: download get files hash=%.8s: %v (returning torrent info without file detail)", hash, err)
		return info, nil
	}
	if files != nil {
		info.Files = buildDownloadFiles(*files)
		// Same counts List() fetches separately — here they're free, this
		// call already has the full file list.
		info.SelectedFiles, info.TotalFiles = countFileSelection(*files)
	}
	return info, nil
}

// Pause suspends downloading for the given torrent without removing it.
func (m *DownloadManager) Pause(ctx context.Context, hash, clientID string) error {
	if hash == "" {
		return ErrDownloadNotFound
	}
	if err := m.verifyOwnership(ctx, hash, clientID); err != nil {
		return err
	}
	pauseCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := m.api.PauseCtx(pauseCtx, []string{hash}); err != nil {
		return fmt.Errorf("download: pause: %w", err)
	}
	return nil
}

// Resume restarts a previously paused/stopped torrent.
func (m *DownloadManager) Resume(ctx context.Context, hash, clientID string) error {
	if hash == "" {
		return ErrDownloadNotFound
	}
	if err := m.verifyOwnership(ctx, hash, clientID); err != nil {
		return err
	}
	resumeCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := m.api.ResumeCtx(resumeCtx, []string{hash}); err != nil {
		return fmt.Errorf("download: resume: %w", err)
	}
	return nil
}

// Delete removes the torrent and its downloaded data. Always deletes data —
// there is no "keep files" variant (§6.2 Assumption #8).
func (m *DownloadManager) Delete(ctx context.Context, hash, clientID string) error {
	if hash == "" {
		return ErrDownloadNotFound
	}
	if err := m.verifyOwnership(ctx, hash, clientID); err != nil {
		return err
	}
	delCtx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	if err := m.api.DeleteTorrentsCtx(delCtx, []string{hash}, true); err != nil {
		return fmt.Errorf("download: delete: %w", err)
	}
	return nil
}

// buildDownloadFiles maps qBittorrent's file list into []DownloadFileInfo,
// ordered by Index. Shared shape with qbtTorrent.buildFiles, but this
// manager has no TorrentFile/Reader abstraction to populate — it only ever
// needs the plain data for JSON responses.
func buildDownloadFiles(raw qbt.TorrentFiles) []DownloadFileInfo {
	sorted := make([]qbt.TorrentFile, len(raw))
	copy(sorted, raw)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Index < sorted[j].Index })

	out := make([]DownloadFileInfo, len(sorted))
	for i, f := range sorted {
		out[i] = DownloadFileInfo{
			Index:      f.Index,
			Name:       f.Name,
			Size:       f.Size,
			Downloaded: int64(float64(f.Progress) * float64(f.Size)),
			Selected:   f.Priority > 0,
		}
	}
	return out
}
