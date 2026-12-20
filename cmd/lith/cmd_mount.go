// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/scttfrdmn/lith/internal/blockstore"
	fusefs "github.com/scttfrdmn/lith/internal/fuse"
	"github.com/scttfrdmn/lith/internal/index"
	"github.com/scttfrdmn/lith/internal/metrics"
	"github.com/scttfrdmn/lith/internal/prefetch"
	"github.com/scttfrdmn/lith/internal/s3client"
	"github.com/spf13/cobra"
)

type mountFlags struct {
	indexFile         string
	cargoship         string
	memCache          string
	diskCache         string
	diskPath          string
	blockSize         string
	maxRange          string
	smallFile         string
	partsMax          string
	coalesceGap       string
	bgzfWholeFileMax  string
	footerTier2       bool
	s3Concurrency     int
	prefetchConc      int
	prefetchBudget    string
	maxReadahead      int64
	readaheadEvidence float64
	evidencePerRun    bool
	evidenceSubBlock  bool
	memoryLimit       string
	demandPreciseNT   bool
	coverageMin       float64
	pfTrace           string
	nicGbps           float64
	siblingWindow     int
	siblingRead       int
	diskWriters       int
	inflightBytes     string
	noRegionCheck     bool
	prefetchPressure  float64
	wireTTFB          bool
	siblingCoverage   bool
	metrics           string
	pprof             string
	timelineCSV       string
	allowOther        bool
	uid               int
	gid               int
	exec              bool
	autoIndexLimit    int
	daemon            bool
	logLevel          string

	// S3 client options (shared with index build).
	noSignRequest bool
	requesterPays bool
	endpoint      string
	pathStyle     bool
	region        string
}

func newMountCmd() *cobra.Command {
	var f mountFlags
	cmd := &cobra.Command{
		Use:   "mount s3://bucket[/prefix] /mnt/point",
		Short: "Mount an S3 bucket as a read-only POSIX filesystem",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			bucket, prefix, err := parseS3URL(args[0])
			if err != nil {
				return err
			}
			return runMount(cmd.Context(), &f, bucket, prefix, args[1])
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&f.indexFile, "index-file", "", "index file to load (built automatically if absent and under --auto-index-limit). A whole-bucket or parent-prefix index can back mounts rooted at any prefix at or below its own root, concurrently")
	fl.StringVar(&f.cargoship, "cargoship", "", "mount a CargoShip 2.1 archive: build the index in-process from this manifest s3:// URL (.gz transparent) and present the archive's original file tree. Fails closed — a manifest that cannot be resolved is an error, never a fallback to listing the bucket. Mutually exclusive with --index-file")
	fl.StringVar(&f.memCache, "mem-cache", "", "memory block cache size (default: 25% of the memory budget -- the smaller of system RAM and the cgroup memory limit, so a container is sized against its own allowance)")
	fl.StringVar(&f.memoryLimit, "memory-limit", "auto", "soft memory limit for the Go runtime, as a size, \"auto\" or \"off\" (#314). The memory tier is live Go heap and at the default GOGC=100 the collector lets the heap grow to about TWICE the live set, so a tier over half the memory budget is an OOM-kill waiting to happen -- measured at next_gc = 2.03x the tier with RSS within 1%% of it. \"auto\" sets a limit at 90%% of the budget in that case, and otherwise a limit near the tier -- the tier plus max(a quarter of it, twice --inflight-bytes) -- so the default 25%% tier is a ~31%% footprint rather than the ~50%% the collector reaches uncapped (#447). The budget is the smaller of the box's RAM and the cgroup memory limit, so a container is sized against its own allowance and not the host's. A GOMEMLIMIT already in the environment is honoured as-is. With a limit in force the collector works harder instead of the kernel killing the process; it must sit comfortably above --mem-cache or the collector cannot meet it")
	fl.StringVar(&f.diskCache, "disk-cache", "0", "disk block cache size (0 disables)")
	fl.StringVar(&f.diskPath, "disk-path", "", "disk cache directory (default $TMPDIR/lith-cache)")
	fl.StringVar(&f.blockSize, "block-size", "8MiB", "block size (1MiB-64MiB)")
	fl.StringVar(&f.maxRange, "max-range", "64MiB", "max coalesced range GET size")
	fl.StringVar(&f.smallFile, "small-file", "4MiB", "fetch files at or below this size whole on first read")
	fl.StringVar(&f.partsMax, "parts-max", "auto", "fetch files at or below this size whole as concurrent block-sized range parts, once the handle's reads prove they tile (#229) — never at open, so a hyperslab or footer probe is served precise instead (0 disables; a single GET below one block). \"auto\" derives it from NIC baseline × first-byte latency, clamped to [--small-file, 64MiB]: a fat pipe fetches whole cheaply, a thin pipe keeps sub-file reads byte-exact (#220)")
	fl.StringVar(&f.coalesceGap, "coalesce-gap", "0", "largest gap between two format-plan/demand fill ranges merged into one range GET (#124); 0 = derive from the NIC baseline × measured first-byte latency, clamped to [256KiB, 64MiB]")
	fl.StringVar(&f.bgzfWholeFileMax, "bgzf-whole-file-max", "512MiB", "for a bgzf data file (BAM/CRAM/VCF.gz) with an index sibling, prefetch it whole on open when at or below this size; above it, prefetch only the index-resolved slice ranges (#107)")
	fl.BoolVar(&f.footerTier2, "footer-tier2", false, "experimental, clustered projections only — byte-precise Parquet/zip projection fetch (#108). Wins on bytes for a clustered projection (~10× vs streaming) but loses on wall-clock for a spread one, where streaming on a fat pipe is faster (#125); off by default. Tier-1 footer+head prefetch always runs regardless")
	fl.IntVar(&f.s3Concurrency, "s3-concurrency", 128, "max concurrent S3 requests")
	fl.IntVar(&f.prefetchConc, "prefetch-concurrency", 0, "max concurrent prefetch fills (0 = --s3-concurrency)")
	fl.StringVar(&f.prefetchBudget, "prefetch-budget", "", "max bytes of un-demanded prefetch (default: 50% of --mem-cache)")
	fl.Int64Var(&f.maxReadahead, "max-readahead", 0, "max sequential readahead window in blocks (0 = 1.5x the bandwidth-delay product, inflight-bytes/block; the 1.5x is empirical, measured on c8gd.16xlarge). An UPPER BOUND, not the window: the mount divides --prefetch-budget/--block-size across the handles being read sequentially and caps the result by this, and it warns at startup when this is not what binds (#297). Idle open descriptors do not shrink it (#301); other concurrent READERS do")
	fl.Float64Var(&f.coverageMin, "prefetch-coverage-min", 0, "EXPERIMENTAL (#316): override the #221 coverage threshold. A handle establishes readahead only when its trailing 16 reads cover at least this fraction of their own byte span; below it the handle is held provisional and prefetches NOTHING. The default 0.5 comes from one characterization (streams >= 0.89, scattered walks <= 0.07) and does not account for concurrent readers of ONE object: the shared kernel page cache serves each handle's siblings' reads, so a handle advancing in order sees coverage near 1/N and never establishes -- 243x slower at 16 readers, with byte amplification of 1.001. Lowering this admits those handles at the cost of also admitting genuinely scattered walks, which over-fetch (4.76x measured on a FITS cutout). 0 uses the default")
	fl.BoolVar(&f.evidencePerRun, "readahead-evidence-per-run", false, "make the readahead evidence gate measure the CURRENT RUN's consumption instead of the handle's lifetime total (#407). EXPERIMENTAL, off by default. The gate bounds a window by bytes the handle has read, but that figure is cumulative and never reset -- so on a scattered-but-locally-sequential walk (a GRIB .idx field sweep, an HDF5 chunk walk, a FITS cutout's row bands) every run is 0.5-2 MB and by the third one the handle has earned a window no single run can justify, then re-places that bet at every re-establishment. An external sweep measured 48 chunks prefetched and 2 used on GRIB, 71/11 on HEMCO, 47/13 on FITS, with a peak window of 5 blocks that this arithmetic reproduces exactly. THOSE FIGURES WERE MEASURED AT RATIO 4, WHICH IS NO LONGER THE DEFAULT, AND AT THE CURRENT IN-REGION DEFAULT OF 2 THIS FLAG DOES NOTHING ON THAT SHAPE: 11.9 MB at ratio 2 over an 8 MiB block earns 2.84 blocks, which floors to the same 2 blocks a 0.5-2 MB run earns, so both bases return the identical window. Discrimination starts at a lifetime consumption of 3*block/ratio = 12.6 MB at the defaults -- below that this flag is inert BY ARITHMETIC, and a sweep of such a shape cannot report anything about it either way. Above it the cumulative basis grows without bound (23 blocks at 100 MB) while a short run stays pinned at 2, which is what the flag is for. A run ends at a seek out of an established pattern, a scattered landing, or a de-establishment; a genuine sequential copy never reaches any of those, so its run is the whole file and this is a no-op for it. NECESSARY AND NOT SUFFICIENT: the dispatch floor is 2 blocks = 16 MiB at the default block size, so a 1 MB run still floors well above what it wants -- closing the rest needs --readahead-subblock-dispatch, which bounds the same residual in BYTES. This flag exists so the two arms can be measured separately, and on its own it is the inert one")
	fl.BoolVar(&f.evidenceSubBlock, "readahead-subblock-dispatch", false, "allow a readahead dispatch SHORTER THAN ONE BLOCK when that is all the handle's evidence earns (#407, arm B). OFF BY DEFAULT: it was briefly on in v1.16.0 and is rolled back, because an index-then-stream reader measured 20% SLOWER with it on (median 0.798 over 5 kept bracketed reps, below both brackets in 8 of 8). It saves bytes on two shapes and costs wall on a third; which one a mount is cannot be known at establishment, so this is an opt-in for an operator who knows their workload. The evidence gate is denominated in BLOCKS and floors at 2, so the smallest window any established handle can be given is 16 MiB at the default 8 MiB block -- while a GRIB .idx field sweep, an HDF5 chunk walk and a FITS cutout's row bands all read 0.5-2 MB per run. This converts that residual from blocks into bytes: a handle that has earned less than the floor is dispatched a contiguous span of exactly what it earned, placed immediately after the read that earned it, so at ratio 2 a 1 MB run asks for 2 MB instead of 16 MiB. IT ONLY ENGAGES FOR A HANDLE THAT HAS ACTUALLY FINISHED AN ESTABLISHED RUN, which a sequential copy never does -- that precondition is the reason it cannot reach a cold streaming reader, which #233 says should fetch MORE rather than less. A HANDLE THAT HAS COLLAPSED TO RANDOM AT LEAST ONCE ALSO QUALIFIES, and that second route is what makes this reach real workloads: an external 2x2 on v1.14.0 found the arm inert on every measured shape, because the finished-run route alone describes a fixture and not the tools -- a GRIB handle establishes ONCE, in its last 12 of 90 reads, and finishes no runs at all, while 67 of its 90 reads are random->random. A plain sequential copy satisfies NEITHER route: the #221 coverage gate holds its first reads provisional as COLD and it never passes through Random, which is what keeps #233's cold streaming reader out. AT THIS SITE THE BASIS IS ALWAYS THE CURRENT RUN, not --readahead-evidence-per-run's choice, because at such a handle's establishment its lifetime consumption is evidence about SCATTERED reading rather than contiguous appetite -- so this flag is independent of that one. WHAT IT IS FOR: GRIB's 3.02x is ONE establishment dispatching window+1 blocks (the +1 is #233's rule that a handle prefetches the block it is IN) = 24 MiB for 2 of 24 chunks used, with the window already at its 2-block floor at EVERY ratio -- so neither a ratio change nor per-run evidence can reach it, which an external ratio-1 null independently confirms. MEASURED EXTERNALLY ON v1.15.0: GRIB 3.02x -> 1.39x and HEMCO 1.79x -> 1.48x, both attributable (all of GRIB's whole fills become prefetch-range; used:issued 2:24 -> 2:5), with GETs 72 -> 71 and 340 -> 339 so the span replaces whole-block fetches rather than fanning out. FITS and three control shapes are unchanged. TWO shapes qualify, not one -- a prediction that only GRIB would move was wrong, because the trigger is a property of the ACCESS PATTERN and not of a file format. Witnesses clean on bytes: a whole-object dd is unchanged, and a scatter-then-stream handle fetched identical bytes in both arms (2953.9 MB), the span firing once at establishment with the window ramping back. WALL CLOCK IS NEUTRAL ON THOSE TWO ROWS (median 1.005 over 11 kept reps on GRIB, 0.974 over 5 on HEMCO, bracketed) WITH UNCOVERED DEMAND MISSES FLAT, so for a walk that stops this is free. IT COST WALL ON AN INDEX-THEN-STREAM READER IN v1.16.0 (median 0.798, below both brackets in 8 of 8 bracketed reps, uncovered misses 81 against 60-62, bytes IDENTICAL) BECAUSE THE SPAN WAS PLACED ONCE AND NEVER EXTENDED: the whole-block frontier cannot move again until the reader crosses a block -- 64 reads at the default 8 MiB block and a 128 KiB read -- so a handle that went on streaming faulted through everything the one span did not cover. THAT IS FIXED: the span now keeps a lead of `earned` bytes ahead of the reader, extended as the reader consumes it, including within a block. Measured locally over a sweep of the stream's phase against the block grid, uncovered reads are now IDENTICAL to the whole-block arm at every phase, where before they were up to 6x higher; the walk's byte saving drops from 12.1x to 8.6x on a 64-field fixture, which is what keeping the lead costs. STILL OFF BY DEFAULT: the wall figure that turned it off was external, so the fix needs an external re-measurement before the default moves again, not a local one. The arm cannot fire where the evidence gate is off, so a cross-region or region-unknown mount is unaffected either way")
	fl.BoolVar(&f.demandPreciseNT, "demand-precise-nontiling", false, "serve a demand read PRECISELY -- its 64 KiB extents rather than its whole 1 MiB chunk -- when the coverage signal has judged this handle's access scattered, even though its block-space state is still Cold (#408). OFF BY DEFAULT BECAUSE IT TRADES BYTES FOR ROUND TRIPS AND THE ARITHMETIC FAVOURS THE ROUND TRIPS. The shape it is for: a ZIP read of a 10 MB archive -- central directory, then 20 random 20 KiB entries -- fetches the WHOLE archive, because a 10 MB object over 8 MiB blocks is 1.25 blocks, 20 of 22 reads land in the SAME block, so the handle never leaves Cold and the byte-exact lane (which keys on Random or Strided) never engages; its trailing coverage meanwhile is 0.056 against the 0.50 threshold. With this on, that shape fetches 3.3 MB instead of 9.4 MB. BUT its fills go 9 to 16: whole-chunk fetching AMORTIZES faults for a scattered reader whose entries cluster -- 20 entries across 10 chunks means two often share one fetch -- so 6.2 MB saved buys 5-20 ms of transfer while 7 extra round trips cost 210-990 ms at a 30-141 ms first byte. Enable it only where EGRESS COST DOMINATES WALL CLOCK: in practice a cross-region or cross-cloud mount reading archives it touches sparsely. It cannot affect a tiling stream, whose coverage is ~1, nor a handle with a committed window, since the coverage judgement and establishment are mutually exclusive by construction")
	fl.Float64Var(&f.readaheadEvidence, "readahead-evidence-ratio", 0, "bound a committed readahead window to this multiple of the bytes a handle has actually read, so one block of contiguous evidence cannot buy the full NIC-sized window (#256/#284). A sequential copy earns the full window once it has consumed max-readahead*block-size/ratio; a reader that wants a slice of a large object never earns it, and stops fetching the whole thing. 0 (default) DECIDES FROM THE REGION PAIR: ratio 2 when the bucket is in this instance's region, off when it is not, and off when neither can be determined (off EC2, IMDS blocked, or a custom --endpoint). That is one IMDS lookup and no extra S3 call, and it makes the gate's state a function of configuration -- the earlier latency-derived policy was load-sensitive and produced 9.1x, 5.1x and 1.05x over-fetch on three identical cells (#349). Negative forces it off. Measured: one process reading one variable of a NetCDF-4 file goes from 54x over-fetch to 2.28x and six concurrently from 5-9x to 2.26x, both free in-region. THE DEFAULT WAS 4 UNTIL A 2-VS-4 SWEEP ACROSS NINE SHAPES FOUND 2 FREE OR BETTER EVERYWHERE (#407), including that one: 59.8 -> 51.4 MB single and 358.6 -> 308.3 MB concurrent, 0.86x bytes in both, with ratio 4 reproducing the historical figures to 0.1 MB as the control. Ratio 1 is identical to 2, because by then every window is at the 2-block dispatch floor; cross-region it costs 1.96x wall on a fast whole-object reader, which is why it is region-gated")
	fl.StringVar(&f.pfTrace, "pf-trace", "", "DIAGNOSTIC (#262): write one CSV row per read describing what the access-pattern detector saw and decided (fh,pid,key,off,len,blk,gap,path,state_before,state_after,window,dispatched,peak_window), with a header line recording the config that produced it. Group by `fh` — one prefetcher is built per open, so that is the unit that makes decisions. `path` says which read path served the row (window|parts|footer), so reads the prefetcher did not drive are marked rather than dropped. Unbounded, and serialized under one mutex. Measured cost at 48 MPI ranks over ~60k traced reads: +0.5-1.6% wall, so the lock is negligible below ~10^5 reads/run; size the trace file for one row per read")
	fl.Float64Var(&f.nicGbps, "nic-gbps", 0, "override the detected NIC bandwidth in Gbps (sizes --inflight-bytes and the readahead window); 0 = detect via ethtool, then EC2 DescribeInstanceTypes baseline, then a fixed fallback")
	fl.IntVar(&f.siblingWindow, "sibling-window", 4, "max index-position gap between successive opens in a directory that still counts as walking it in key order (#63)")
	fl.IntVar(&f.siblingRead, "sibling-readahead", 16, "how many following siblings a detected directory walk prefetches whole (0 disables)")
	fl.IntVar(&f.diskWriters, "disk-writers", 4, "write-behind workers for the disk cache")
	fl.BoolVar(&f.siblingCoverage, "prefetch-sibling-coverage", false, "count a hole in a handle's read stream as covered when ANOTHER DESCRIPTOR IS OPEN on the same object AND the bytes in the hole were already DEMANDED through lith (#316). EXPERIMENTAL, off by default. BOTH conditions are required and they cover different hole sizes: lith fetches a whole 1 MiB chunk to serve a 128 KiB read, so for holes SMALLER than a chunk a reader's own demand fetches already satisfy the demanded condition and the sibling condition is the only guard -- without it a lone STRIDED reader discounts its own holes and establishes, which is #222's shape. The demanded condition holds the band between a chunk and a block. Holes wider than --block-size reach neither, because the byte-gap gate forces Random before coverage is consulted. THE CASE: lith opens with FOPEN_KEEP_CACHE so every descriptor on an inode shares the kernel page cache, a sibling's reads are served by the kernel and never reach lith, each handle's own stream is punctate with coverage about 1/N, and from four concurrent readers of one object the #221 coverage gate holds every handle provisional so NOTHING prefetches -- measured 243x slower than one reader alone with byte amplification of 1.001, so no byte or request counter can see it. Measured with this flag at the default coverage-min: 16 of 16 readers establish, wall 67s -> 2.9s, and 0.67 GB fetched for 0.54 GB read, which is more byte-efficient than either --prefetch-coverage-min 0.05 (1.89 GB) or O_DIRECT (0.86-1.53 GB)")
	fl.BoolVar(&f.wireTTFB, "wire-ttfb", false, "export lith_s3_wire_ttfb_seconds: first-byte latency as the HTTP transport sees it, next to lith_ttfb_seconds from the fill path (#350). A DIAGNOSTIC, not a tuning knob -- if the wire figure is low while the fill figure is high, the delay is above the wire (SDK middleware, deserialization, or the fill goroutine waiting to be rescheduled) rather than at the endpoint. It forces the plain-*http.Client path instead of the AWS SDK's BuildableClient, because that one exposes no RoundTripper hook, so do not leave it on in production")
	fl.Float64Var(&f.prefetchPressure, "prefetch-pressure-max", 0, "drop a prefetch dispatch when outstanding prefetch commitment already exceeds this fraction of the memory tier's realized capacity (#313). 0 (default) DECIDES FROM THE EVIDENCE GATE, which covers the complementary case: 0.85 where that gate is OFF (cross-region, or where the bucket's region cannot be determined), and off where it is ON -- in-region each handle is already bounded by its own consumed bytes and this gate was measured never to bind there (peak pressure 0.50, zero holds, because --prefetch-budget defaults to half the tier). Negative forces it off, including on a mount where the default would engage. MEASURED BAND 0.85-1.0: at 1.0 wall is 2.8x better than an unbounded start (41 s vs 116 s) with 71-119 unread chunks still evicted; at 0.85 evictions reach 0-4 for about 10% more wall; at 0.5 it over-throttles by 55% while buying nothing over 0.85. The default is the low end because this engages only where a discarded byte is billed egress. ABOVE 1.0 IT CANNOT WORK -- it admits more unread bytes than the tier holds, so the tier still evicts (1.3 held pressure exactly as asked and still evicted ~2100). IT BOUNDS BYTES, NOT FAIRNESS: reader spread stays 2.3-3.1 at every threshold against ~1.05 with the evidence gate on, so this limits the collapse rather than fixing it")
	fl.BoolVar(&f.noRegionCheck, "no-region-check", false, "do not warn when the bucket's region differs from this instance's region. The warning is advisory and costs one IMDS lookup; silence it for a deliberately cross-region mount, or where IMDS is blocked and you do not want the attempt (#362)")
	fl.StringVar(&f.inflightBytes, "inflight-bytes", "", "max bytes in flight to S3 (default: 2 × NIC bandwidth × 100ms)")
	fl.StringVar(&f.metrics, "metrics", "", "serve Prometheus metrics on this address (e.g. :9101); serves only /metrics (no pprof)")
	fl.StringVar(&f.pprof, "pprof", "", "serve net/http/pprof debug handlers on this address (e.g. 127.0.0.1:6060); off by default. SECURITY: exposes argv and an on-demand CPU/goroutine profiling DoS — bind to localhost and never expose to untrusted networks")
	fl.StringVar(&f.timelineCSV, "timeline-csv", "", "diagnostic (#70): record a per-chunk demand-read timeline (join-wait, in-flight depth, prefetch-dispatch→open lag) and write it here on unmount")
	fl.BoolVar(&f.allowOther, "allow-other", false, "allow other users to access the mount")
	fl.IntVar(&f.uid, "uid", os.Getuid(), "owner uid for all files")
	fl.IntVar(&f.gid, "gid", os.Getgid(), "owner gid for all files")
	fl.BoolVar(&f.exec, "exec", false, "report files as mode 0555 instead of 0444")
	fl.IntVar(&f.autoIndexLimit, "auto-index-limit", 5_000_000, "max keys to auto-index at mount")
	fl.BoolVar(&f.daemon, "daemon", false, "fork into the background after the mount is ready")
	fl.StringVar(&f.logLevel, "log-level", "info", "log verbosity: debug, info, warn, error")
	fl.BoolVar(&f.noSignRequest, "no-sign-request", false, "send anonymous requests (public buckets)")
	fl.BoolVar(&f.requesterPays, "requester-pays", false, "add the requester-pays header to every request")
	fl.StringVar(&f.endpoint, "endpoint", "", "override the S3 endpoint")
	fl.BoolVar(&f.pathStyle, "path-style", false, "use path-style addressing")
	fl.StringVar(&f.region, "region", "", "bucket region (resolved from the bucket if empty)")
	return cmd
}

// checkPFTracePath fails when --pf-trace names a path that cannot be written. It
// creates the file, which is also what the mount will do, so a success here means
// the trace will actually be produced.
func checkPFTracePath(path string) error {
	if path == "" {
		return nil
	}
	tf, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("--pf-trace %q: %w (the trace is the point of the run; refusing to mount without it)", path, err)
	}
	return tf.Close()
}

func runMount(ctx context.Context, f *mountFlags, bucket, prefix, mountpoint string) error {
	// Validate an explicitly-requested trace path BEFORE the daemon fork. Under
	// --daemon the child's logs go to /tmp/lith-<uid>-mount.log, so an unwritable
	// path used to mount *successfully* and bury the reason there: a whole
	// characterization job would run and yield no trace, non-fatally and invisibly,
	// in exactly the mode a capture uses (#264). A diagnostic the operator asked for
	// by name is not best-effort.
	if err := checkPFTracePath(f.pfTrace); err != nil {
		return err
	}
	if f.daemon && !isDaemonChild() {
		return daemonize()
	}
	log := newLoggerAt(parseLogLevel(f.logLevel))
	slog.SetDefault(log) // so package-level slog.Debug diagnostics (e.g. footer plan) honor --log-level

	if f.cargoship != "" && f.indexFile != "" {
		return fmt.Errorf("--cargoship and --index-file are mutually exclusive")
	}

	blockSize, err := parseSize(f.blockSize)
	if err != nil {
		return err
	}
	if blockSize < 1<<20 || blockSize > 64<<20 {
		return fmt.Errorf("block size must be between 1MiB and 64MiB")
	}
	memCache := defaultMemCacheBytes()
	if f.memCache != "" {
		memCache, err = parseSize(f.memCache)
		if err != nil {
			return err
		}
	}
	diskCache, err := parseSize(f.diskCache)
	if err != nil {
		return err
	}
	maxRange, err := parseSize(f.maxRange)
	if err != nil {
		return err
	}
	var prefetchBudget int64
	if f.prefetchBudget != "" {
		if prefetchBudget, err = parseSize(f.prefetchBudget); err != nil {
			return err
		}
	}
	smallFile, err := parseSize(f.smallFile)
	if err != nil {
		return err
	}
	coalesceGap, err := parseSize(f.coalesceGap)
	if err != nil {
		return err
	}
	// partsMax "auto" (the default) is resolved from the device once the NIC
	// baseline is known (below); a negative sentinel carries "derive" until then.
	// An explicit size (or 0 to disable) is honored as given.
	var partsMax int64 = -1
	if f.partsMax != "auto" {
		partsMax, err = parseSize(f.partsMax)
		if err != nil {
			return err
		}
	}
	bgzfWholeFileMax, err := parseSize(f.bgzfWholeFileMax)
	if err != nil {
		return err
	}
	diskPath := f.diskPath
	if diskPath == "" {
		diskPath = filepath.Join(os.TempDir(), "lith-cache")
	}
	if diskCache > 0 {
		if w := diskCacheWarning(diskPath); w != "" {
			log.Warn("disk cache location", "path", diskPath, "warning", w)
		}
	}

	// --wire-ttfb needs the metrics registry, which is built below; the closure defers the
	// nil check to call time so the two can be constructed in either order.
	var wireMet **metrics.Metrics
	var wireTrace s3client.WireTraceFunc
	if f.wireTTFB {
		holder := new(*metrics.Metrics)
		wireMet = holder
		wireTrace = func(s s3client.WireSample) {
			(*holder).S3WireTTFB(metrics.WireSplit{
				Wire: s.Wire, ConnAcquire: s.ConnAcquire,
				Write: s.Write, Endpoint: s.Endpoint, Reused: s.Reused,
			})
		}
	}
	client, err := newS3Client(ctx, s3client.Config{
		Bucket:        bucket,
		Region:        f.region,
		WireTrace:     wireTrace,
		NoSignRequest: f.noSignRequest,
		RequesterPays: f.requesterPays,
		Endpoint:      f.endpoint,
		PathStyle:     f.pathStyle,
		Concurrency:   f.s3Concurrency,
	})
	if err != nil {
		return err
	}

	// Cross-region mount warning (#362). lith has both regions in hand -- the client
	// resolved the bucket's to sign at all -- and said nothing, so two instances went into
	// chasing a ~70-96x slowdown as a performance bug. Non-fatal: a cross-region mount is
	// legitimate, it just must not be accidental.
	warnCrossRegion(ctx, log, client, bucket, f.noRegionCheck)
	if w := pressureMaxWarning(f.prefetchPressure); w != "" {
		log.Warn("prefetch pressure gate", "warning", w)
	}

	// The evidence gate's input (#349): resolved once, here, and never from a measurement.
	// It decides whether the #284 over-fetch gate engages -- in-region it took six
	// concurrent slice readers from 5-9x over-fetch to 1.00x at no wall-clock cost, and
	// cross-region it costs a measured 1.96x on a fast whole-object reader, so the two
	// cases genuinely differ and the region pair is what distinguishes them.
	nearRegion, regionKnown := regionPair(ctx, client)
	log.Info("evidence gate input", "same_region", nearRegion, "region_known", regionKnown)

	// The two gates are decided together, from one input, because they cover complementary
	// mounts (#313). The evidence gate bounds each handle by its own consumed bytes; where it
	// is off there is no consumption bound at all, and that is where the concurrent-start
	// overshoot lives (peak pressure 8.000 = N handles x a half-tier budget each). Logged
	// side by side so which one is in force is greppable rather than inferred -- #362 was an
	// afternoon lost to a condition the mount knew and did not say.
	evidenceRatio := fusefs.EvidenceRatioFor(f.readaheadEvidence, nearRegion, regionKnown)
	pressureMax := pressureMaxFor(f.prefetchPressure, evidenceRatio)
	log.Info("prefetch admission", "evidence_ratio", evidenceRatio, "pressure_max", pressureMax)

	var (
		ix       *index.Index
		closeIdx func() error
		manifest string // set for a --cargoship mount (recorded, shown by `lith mounts`)
	)
	// Pointer-based mount (#167): s3://bucket/dataset@current or @<version-id>.
	// Resolve the published version's prebuilt index and mount the archive's own
	// file tree (root ""), not the S3 dataset prefix. The @ref is stripped from
	// the prefix here; a plain prefix (dataset == prefix, ref == "") is unchanged.
	dataset, ref := splitPointerRef(prefix)
	rootPrefix := prefix
	var resolvedVersion string // the published version id, for @ref mounts (refresh + record)
	if ref != "" {
		if f.cargoship != "" || f.indexFile != "" {
			return fmt.Errorf("s3://…@%s is mutually exclusive with --cargoship and --index-file", ref)
		}
		ix, resolvedVersion, err = resolvePointer(ctx, client, bucket, dataset, ref)
		if err != nil {
			return err // fail closed: no fallback to listing (#141)
		}
		rootPrefix = ""
		manifest = "s3://" + bucket + "/" + dataset + "@" + ref
		log.Info("mounted published dataset", "dataset", dataset, "ref", ref, "version", resolvedVersion, "keys", ix.Len())
	} else if f.cargoship != "" {
		// Fail-closed CargoShip mount: build the archive index in-process from the
		// manifest. A resolution failure returns an error here — it must NEVER fall
		// through to loadOrBuildIndex's whole-bucket listing (#137 auto-list footgun).
		manBucket, manKey, perr := parseCargoshipManifestArg(f.cargoship, bucket)
		if perr != nil {
			return perr
		}
		if manBucket != bucket {
			return fmt.Errorf("--cargoship manifest is in bucket %q but the mount is s3://%s; the archive chunks must be in the mounted bucket", manBucket, bucket)
		}
		ix, err = buildCargoshipIndex(ctx, client, bucket, manKey, f.exec, log)
		if err != nil {
			return err
		}
		manifest = manKey
		log.Info("mounted cargoship archive", "source", "cargoship", "manifest", manKey, "keys", ix.Len())
	} else {
		ix, closeIdx, err = loadOrBuildIndex(ctx, f, client, bucket, prefix, log)
		if err != nil {
			return err
		}
	}
	if closeIdx != nil {
		defer func() { _ = closeIdx() }()
	}

	// Provenance check for EVERY path above (#217, M17-B case 2). An index names keys and
	// the bucket comes from the mount, so an index built against one bucket and loaded
	// against another resolves every key in the wrong bucket — serving whatever lives at
	// those keys, with sizes and mtimes from the index, so nothing looks wrong until a
	// checksum fails. In-process builds (auto-list, --cargoship) pass trivially; the paths
	// this guards are --index-file, --index and @ref, where the index is a loaded artifact.
	if err := checkIndexBucket(ix, bucket, indexSourceName(f)); err != nil {
		return err
	}

	// Root the mount at the requested prefix. For an auto-built index this is a
	// pass-through (it was built at the prefix); for a loaded index built at or
	// above the prefix, it is a sub-root view — so one whole-bucket index can
	// back many prefix mounts (#90). Rejects a prefix the index cannot serve.
	root, err := ix.Root(rootPrefix)
	if err != nil {
		return err
	}

	var met *metrics.Metrics
	if f.metrics != "" {
		met = metrics.New()
	}
	if wireMet != nil {
		*wireMet = met // nil-safe: S3WireTTFB is a no-op without --metrics
	}
	// Diagnostic (#70): when --timeline-csv is set, the per-chunk timeline
	// recorder is the block-store Recorder (it also tallies the basic counters).
	// It implements the optional chunkTimelineRecorder extension, so the block
	// store captures join-wait/dispatch events; a plain metrics recorder does not.
	var tl *mountTimeline
	var rec blockstore.Recorder = met // nil-safe
	if f.timelineCSV != "" {
		tl = newMountTimeline()
		rec = tl
	}
	// Resolve NIC bandwidth (baseline drives the in-flight budget; #79). Cache
	// nic.json next to the index so repeat mounts and boxes without
	// ec2:DescribeInstanceTypes still get a real answer.
	nicDir := os.TempDir()
	if f.indexFile != "" {
		nicDir = filepath.Dir(f.indexFile)
	}
	nic := resolveNIC(ctx, nicDir, f.nicGbps)
	if nic.Source != "" {
		log.Info("nic bandwidth", "baseline_gbps", nic.BaselineGbps, "peak_gbps", nic.PeakGbps, "source", nic.Source)
	} else {
		log.Info("nic bandwidth", "source", "unknown (using fixed in-flight fallback)")
	}
	// THE PEAK-VS-BASELINE WARNING BELONGS HERE, not only in doctor (#239). The mistake is
	// made on this command line -- a tester passed --nic-gbps 15 for a c7g.4xlarge whose
	// baseline is 7.5 and paid 654 MB against 382 MB for the same data, for an
	// indistinguishable wall clock -- and `lith doctor` is opt-in, so the one place the error
	// is committed said nothing about it. Same one-consumer gap as #240/#242/#346/#393.
	//
	// Only when an override is set, so an ordinary mount pays nothing: resolveNIC
	// short-circuits on the override and therefore learns nothing about the real device, so
	// the comparison needs a second resolution with the override ignored. An un-overridden
	// mount already pays that cost on its own detection, and the result is cached.
	if f.nicGbps > 0 {
		if w := nicOverrideWarning(f.nicGbps, resolveNIC(ctx, nicDir, 0)); w != "" {
			log.Warn("nic bandwidth", "warning", w)
		}
	}
	// Why each earlier source did not answer (#317). The chain used to log only its winner,
	// so an IAM denial on DescribeInstanceTypes was invisible: the operator saw a plausible
	// number and had no reason to think an exact one was one policy action away. WARN rather
	// than INFO when the winner is itself an admission of ignorance, because that is the case
	// where reading these lines changes what someone does.
	logNICAttempts(log, nic)
	if err := validateInflightBytes(f.inflightBytes); err != nil {
		return err
	}
	inflight, inflightDesc := computeInflightBytes(f.inflightBytes, nic.BaselineGbps)
	log.Info("inflight-bytes budget", "budget", inflightDesc)
	// Resolved HERE, after the inflight budget and before the blockstore exists, because the
	// automatic limit is sized from both the tier and the bytes in flight (#447), and because
	// the failure the warnings predict is the process being killed (#314): they must land
	// before the tier starts filling, not after the mount is serving. Only the index has been
	// read by now. The budget is the cgroup limit when there is one, not the host's MemTotal --
	// see memBudgetBytes.
	budget := memBudgetBytes()
	memLimit, err := applyMemoryLimit(log, f.memoryLimit, memCache, budget, inflight)
	if err != nil {
		return err
	}
	if w := memTierHeadroomWarning(memCache, budget, memLimit); w != "" {
		log.Warn("memory tier", "warning", w)
	}
	if w := memoryLimitWarning(memLimit, memCache); w != "" {
		log.Warn("memory limit", "warning", w)
	}
	// Device-derived coalesce gap inputs (#124/session 30): NIC baseline in
	// bytes/s and a first-byte-latency seed (refined by the blockstore's rolling
	// median of measured fills). 40 ms is a typical in-region S3 first byte.
	nicBytesPerSec := int64(nic.BaselineGbps * 1e9 / 8)
	ttfbSeed := 40 * time.Millisecond
	// Resolve --parts-max=auto (#220): whole-fetching a small object at open is
	// right when fetching it costs about one round-trip anyway, and wrong when the
	// app wants a slice — and size alone cannot tell those apart. The size below
	// which the whole-fetch is ~one round-trip is the bandwidth-delay product,
	// NIC baseline × first-byte latency (the same arithmetic as byteExactThreshold,
	// one layer up). Clamp to [--small-file, 64MiB]: the floor keeps genuinely
	// small files (the CargoShip tree walk) whole; the cap never exceeds the former
	// fixed default, so a fat pipe stays aggressive and a thin pipe — where the
	// whole-fetch actually costs wall-clock — keeps sub-file reads byte-exact.
	if partsMax < 0 {
		const partsMaxCap = 64 << 20
		derived := int64(float64(nicBytesPerSec) * ttfbSeed.Seconds())
		if derived < smallFile {
			derived = smallFile
		}
		if derived > partsMaxCap {
			derived = partsMaxCap
		}
		partsMax = derived
		log.Info("parts-max", "bytes", partsMax, "source", "device-derived (NIC baseline × TTFB, clamped)",
			"nic_bytes_per_s", nicBytesPerSec, "ttfb_seed", ttfbSeed)
	} else {
		log.Info("parts-max", "bytes", partsMax, "source", "--parts-max")
	}
	// Default the readahead window to the bandwidth-delay product so a single
	// reader can fill the NIC on a cold read (#56).
	f.maxReadahead = effectiveReadahead(f.maxReadahead, inflight, blockSize)
	bs, err := blockstore.New(client, blockstore.Config{
		Bucket:              bucket,
		BlockSize:           blockSize,
		MemCache:            memCache,
		DiskCache:           diskCache,
		DiskPath:            diskPath,
		MaxRange:            maxRange,
		S3Concurrency:       f.s3Concurrency,
		PrefetchConcurrency: f.prefetchConc,
		PrefetchBudget:      prefetchBudget,
		PrefetchPressureMax: pressureMax,
		CoalesceGap:         coalesceGap, // 0 → device-derived
		NICBytesPerSec:      nicBytesPerSec,
		TTFB:                ttfbSeed,
		DiskWriters:         f.diskWriters,
		InflightBytes:       inflight,
		Recorder:            rec, // nil-safe; timeline recorder when --timeline-csv
	})
	if err != nil {
		return err
	}
	defer bs.Close()
	// Both knobs resolved, so the one way the pressure gate self-throttles is now checkable
	// (#313). Done after New because the tier's realized capacity is shards x per-shard, not
	// the requested --mem-cache, and the budget may have been derived from it.
	if w := pressureBudgetWarning(pressureMax, bs.PrefetchBudgetBytes(), bs.MemCap()); w != "" {
		log.Warn("prefetch pressure gate", "warning", w)
	}
	effConc := f.prefetchConc
	if effConc <= 0 {
		effConc = f.s3Concurrency
	}
	if coalesceGap > 0 {
		log.Info("coalesce gap", "bytes", bs.CoalesceGap(), "source", "--coalesce-gap")
	} else {
		// The gap is NIC_baseline × TTFB / C, C = usable prefetch concurrency (#31);
		// the value logged is at full concurrency (FillBatch caps C at a batch's run
		// count). If it is ≥ a fill block, footer projections stream instead.
		log.Info("coalesce gap", "bytes", bs.CoalesceGap(), "source", "device-derived",
			"nic_bytes_per_s", nicBytesPerSec, "ttfb_seed", ttfbSeed, "concurrency", effConc)
	}
	// The readahead window a single handle will ACTUALLY get, which is not always the
	// configured one: the prefetch budget is a byte budget divided by the block size, so
	// it can bind first and used to do so silently (#297). Logged from the store's own
	// budget rather than a second derivation of it.
	// All three bounds on outstanding prefetch, with the binding one named (#298). They are
	// derived from three different quantities -- an empirical multiple of the
	// bandwidth-delay product, a fraction of RAM, and NIC x latency -- and in the shipping
	// default they disagree by 1.5x, with the smallest winning. Logging them separately (as
	// this did) left a tuner turning a knob that was not in play; raising --max-readahead
	// from 223 to 492 once measured +3% for exactly that reason.
	effW, bound := effectiveWindow(f.maxReadahead, bs.PrefetchBudgetBlocks())
	fullAt, floorAt := windowCoverage(effW, bs.PrefetchBudgetBlocks())
	log.Info("prefetch bounds",
		"window_blocks", effW,
		"window_bound", bound,
		"window_commit_bytes", effW*blockSize,
		"prefetch_budget_bytes", bs.PrefetchBudgetBytes(),
		"inflight_bytes", inflight,
		"binding", bindingBound(effW*blockSize, bs.PrefetchBudgetBytes(), inflight),
		// How many concurrent open descriptors keep the window above, and at, the floor.
		// The budget is divided by the OPEN DESCRIPTOR count -- across processes, including
		// descriptors never read -- so these are reached by files other readers hold open
		// and not only by this mount's own concurrency (#301).
		"full_window_descriptors", fullAt,
		"floor_at_descriptors", floorAt)
	// The hint names who can ignore it. #301's cost was streaming readers held at the floor; a
	// small tier chosen to share the box with many INDEXED REGION readers trips the same
	// arithmetic and pays nothing for it -- a 3 GiB tier under 64 BAM region readers evicted
	// nothing unread at 1.001x bytes, matching the EBS copy's wall clock (#452). A warning that
	// fires on a working configuration with no way to tell teaches operators to ignore it.
	if fullAt < 2 {
		log.Warn("the prefetch budget cannot give two concurrent readers a full window",
			"full_window_descriptors", fullAt,
			"window_blocks", effW,
			"prefetch_budget_bytes", bs.PrefetchBudgetBytes(),
			"hint", "--prefetch-budget is the numerator of each reader's share; raise it, or lower --max-readahead. "+
				"This costs whole-file STREAMING readers; readers doing indexed region reads do not need full "+
				"windows, and a small tier for them has measured free (#452)")
	}
	if effW != f.maxReadahead {
		log.Warn("readahead window reduced by a tighter bound",
			"configured_blocks", f.maxReadahead, "effective_blocks", effW, "bound", bound,
			"prefetch_budget_bytes", bs.PrefetchBudgetBytes(), "block_size", blockSize)
	}
	met.RegisterQueueDepth(func() float64 { return float64(bs.QueueDepth()) })

	// The single prefetch policy object (#64): per-handle readahead, sibling
	// readahead (#63), and small-file parts (#69) all draw on the one budget and
	// query the Index for neighborhoods through it.
	limits := prefetch.NewPolicy(
		bs.PrefetchBudgetBytes(),
		prefetch.DeviceLimits{
			NICBDPBytes:    inflight,
			MemCacheBytes:  memCache,
			DiskWriteBPS:   0, // populated once the disk tier reports a sustained rate
			NICBytesPerSec: nicBytesPerSec,
			TTFB:           ttfbSeed,
		},
		func(key string, n int) []prefetch.Sibling {
			sibs := root.Neighborhood(key, n)
			out := make([]prefetch.Sibling, len(sibs))
			for i, s := range sibs {
				out[i] = prefetch.Sibling{Key: s.Key, Size: s.Size, ETagHash: s.ETagHash}
			}
			return out
		},
	)

	fcfg := fusefs.Config{
		Index:                   root,
		Store:                   bs,
		Metrics:                 met,
		UID:                     uint32(f.uid),
		GID:                     uint32(f.gid),
		SmallFile:               smallFile,
		PartsMax:                partsMax,
		BgzfWholeFileMax:        bgzfWholeFileMax,
		DisableFooterTier2:      !f.footerTier2,
		MaxReadahead:            f.maxReadahead,
		ReadaheadEvidenceRatio:  f.readaheadEvidence,
		ReadaheadEvidencePerRun: f.evidencePerRun,
		ReadaheadSubBlock:       f.evidenceSubBlock,
		DemandPreciseNonTiling:  f.demandPreciseNT,
		SiblingCoverage:         f.siblingCoverage,
		NearRegion:              nearRegion,
		RegionKnown:             regionKnown,
		CoverageMin:             f.coverageMin,
		PFTracePath:             f.pfTrace,
		SiblingWindow:           f.siblingWindow,
		SiblingReadahead:        f.siblingRead,
		Limits:                  limits,
	}

	srv, swapper, err := fusefs.Mount(mountpoint, fcfg, fusefs.MountOptions{
		AllowOther: f.allowOther,
		FsName:     "s3://" + bucket,
	})
	if err != nil {
		return fmt.Errorf("mount: %w", err)
	}
	log.Info("mounted", "bucket", bucket, "prefix", prefix, "mountpoint", mountpoint, "root", root.Prefix(), "keys", root.Len())
	log.Info("s3 transport", "info", s3client.TransportInfo(f.s3Concurrency), "s3_concurrency", f.s3Concurrency)
	// The FUSE transport, for symmetry with the line above: the S3 side has always been
	// observable at mount and this side never was. max_read is what bounds every read lith
	// receives (a 1 MiB chunk arrives in eight of them), and max_background bounds
	// kernel-initiated readahead mount-wide. See internal/fuse/mount.go for why max_read is
	// 128 KiB deliberately and max_background is a default nobody has measured.
	// The memory tier's realized geometry (#307). A shard that cannot hold one chunk refuses
	// every store silently, so the configuration that produces it has to be said out loud.
	if shards, perShard := bs.MemCacheGeometry(); shards > 0 {
		log.Info("memory tier", "bytes", memCache, "shards", shards, "bytes_per_shard", perShard,
			"chunks_per_shard", perShard/blockstore.ChunkSize)
		if memCache > 0 && perShard < blockstore.ChunkSize {
			log.Warn("memory tier accepts nothing: a shard cannot hold one chunk, so every "+
				"store is refused and every read is a miss",
				"bytes", memCache, "bytes_per_shard", perShard,
				"chunk_size", int64(blockstore.ChunkSize),
				"hint", fmt.Sprintf("set --mem-cache to at least %d bytes, or 0 to disable "+
					"caching deliberately", int64(blockstore.ChunkSize)))
		}
	}
	if ks := srv.KernelSettings(); ks != nil {
		log.Info("fuse transport",
			"max_read_bytes", fusefs.NegotiatedMaxWrite(),
			"reads_per_chunk", int64(blockstore.ChunkSize)/fusefs.NegotiatedMaxWrite(),
			"max_background", fusefs.NegotiatedMaxBackground(),
			"congestion_threshold", fusefs.NegotiatedMaxBackground()*3/4,
			"kernel_max_readahead_bytes", ks.MaxReadAhead,
			"kernel_proto", fmt.Sprintf("%d.%d", ks.Major, ks.Minor))
	}

	// Record the mount so `lith mounts`/`lith umount` can find it (#91); removed
	// on clean exit. Best-effort — a record failure must not fail the mount.
	if p, werr := writeMountRecord(mountRecord{
		PID: os.Getpid(), Mountpoint: mountpoint, Bucket: bucket, Root: root.Prefix(),
		IndexFile: f.indexFile, Manifest: manifest, Version: resolvedVersion, Start: time.Now(),
	}); werr != nil {
		log.Warn("could not write mount record", "err", werr)
	} else {
		defer removeMountRecord(mountpoint)
		_ = p
	}

	// Serve Prometheus metrics if requested. This endpoint serves ONLY /metrics;
	// pprof lives behind the separate opt-in --pprof flag below so scrape targets
	// (often reachable network-wide) never expose the pprof surface.
	var metricsSrv *http.Server
	if met != nil {
		// The mount is already serving by here (Mount succeeded above), so /readyz
		// reports ready as soon as the endpoint is reachable.
		ready := newReadiness("starting")
		ready.set(true, "mounted and serving")
		metricsSrv = &http.Server{Addr: f.metrics, Handler: newMetricsMux(met, ready)}
		go func() {
			if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Warn("metrics server stopped", "err", err)
			}
		}()
		log.Info("metrics endpoint", "addr", f.metrics)
	}

	// Serve net/http/pprof only when explicitly opted in via --pprof. The mutex
	// and block profilers (which tax the hot path) are enabled only here, so a
	// plain --metrics mount pays none of that cost. SECURITY: this surface leaks
	// argv (/cmdline) and allows an on-demand CPU/goroutine DoS (/profile, /trace)
	// — the flag help recommends binding to localhost.
	var pprofSrv *http.Server
	if f.pprof != "" {
		runtime.SetMutexProfileFraction(1)
		runtime.SetBlockProfileRate(1)
		pprofSrv = &http.Server{Addr: f.pprof, Handler: newPprofMux()}
		go func() {
			if err := pprofSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Warn("pprof server stopped", "err", err)
			}
		}()
		log.Info("pprof endpoint", "addr", f.pprof)
	}

	// If we were forked as a daemon child, tell the parent the mount is ready.
	signalDaemonReady()

	// Clean unmount on SIGINT/SIGTERM.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Info("unmounting")
		if metricsSrv != nil {
			_ = metricsSrv.Close()
		}
		if pprofSrv != nil {
			_ = pprofSrv.Close()
		}
		if err := srv.Unmount(); err != nil {
			log.Warn("unmount failed; retrying via lazy unmount", "err", err)
		}
	}()

	// `lith refresh` (#167): on SIGHUP, re-resolve @current (or the pinned ref) and,
	// if the version changed, atomically swap the index. Explicit only — no polling.
	// Open handles keep the version they resolved against; only new lookups see the
	// swap. A version-changing swap on a gateway is a different (refused) story, but
	// a single-client FUSE mount hot-swaps cleanly. Failures keep the current version.
	if ref != "" && swapper != nil {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() {
			for range hup {
				newIx, newV, rerr := resolvePointer(ctx, client, bucket, dataset, ref)
				if rerr != nil {
					log.Warn("refresh failed; keeping current version", "version", resolvedVersion, "err", rerr)
					continue
				}
				if newV == resolvedVersion {
					log.Info("refresh: already at current version", "version", resolvedVersion)
					continue
				}
				newRoot, rerr := newIx.Root("")
				if rerr != nil {
					log.Warn("refresh: cannot root new index; keeping current version", "err", rerr)
					continue
				}
				old := resolvedVersion
				swapper.SwapIndex(newRoot)
				resolvedVersion = newV
				_ = updateMountRecordVersion(mountpoint, newV)
				log.Info("refreshed published dataset", "from", old, "to", newV, "keys", newRoot.Len())
			}
		}()
	}

	srv.Wait() // blocks until unmounted
	log.Info("unmounted", "stale_objects", len(bs.StaleKeys()))

	// Flush the #70 timeline on clean unmount.
	if tl != nil {
		if n, werr := tl.writeCSV(f.timelineCSV); werr != nil {
			log.Warn("timeline CSV write failed", "err", werr)
		} else {
			log.Info("timeline written", "file", f.timelineCSV, "rows", n)
			_, _ = fmt.Fprint(os.Stderr, "\n=== #70 chunk timeline ===\n", tl.summary())
		}
	}
	return nil
}

// newMetricsMux builds the --metrics mux. It serves ONLY /metrics; the pprof
// handlers are deliberately not registered here (see F1) so a network-reachable
// scrape target does not expose the pprof surface.
func newMetricsMux(met *metrics.Metrics, ready *readiness) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", met.Handler())
	addHealth(mux, ready)
	return mux
}

// newPprofMux builds the --pprof mux with the net/http/pprof handlers. It is
// wired only when --pprof is set; the addr should be a localhost address.
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

// loadOrBuildIndex loads the index from --index-file, or builds it from the
// bucket when the file is absent (capped by --auto-index-limit). The returned
// close function (if non-nil) releases an mmap.
func loadOrBuildIndex(ctx context.Context, f *mountFlags, client s3client.API, bucket, prefix string, log *slog.Logger) (*index.Index, func() error, error) {
	if f.indexFile != "" {
		if _, err := os.Stat(f.indexFile); err == nil {
			ix, closeFn, oerr := index.Open(f.indexFile)
			if oerr != nil {
				return nil, nil, fmt.Errorf("open index %s: %w", f.indexFile, oerr)
			}
			log.Info("loaded index", "file", f.indexFile, "keys", ix.Len())
			return ix, closeFn, nil
		}
	}

	// Auto-build (bounded by the auto-index limit).
	log.Info("building index", "bucket", bucket, "prefix", prefix, "auto_index_limit", f.autoIndexLimit)
	ix, err := index.BuildFromList(ctx, client, index.ListOptions{
		Options: index.Options{Bucket: bucket, Prefix: prefix, Exec: f.exec, Logger: log},
		MaxKeys: f.autoIndexLimit,
	})
	if err != nil {
		if errors.Is(err, index.ErrTooManyKeys) {
			return nil, nil, fmt.Errorf("bucket has more than %d keys; run `lith index build s3://%s/%s --index-file <file>` first, then mount with --index-file",
				f.autoIndexLimit, bucket, prefix)
		}
		return nil, nil, err
	}
	if f.indexFile != "" {
		if err := ix.Save(f.indexFile); err != nil {
			log.Warn("failed to persist auto-built index", "err", err)
		}
	}
	return ix, nil, nil
}
