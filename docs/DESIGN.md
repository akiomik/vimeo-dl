# Download redesign

Status: accepted on 2027-01-02. The order of work below shows what is done.

## Problem

- Segments are requested one at a time: every video segment, then every audio segment.
- Each segment therefore costs a full round trip, and the whole download is limited to the speed the server gives to one response.
- Local work is not the bottleneck. With no network delay, v0.3.3 stores 660 MB in about 1.7 s, and the FFmpeg stream copy of a 299 MB video takes 0.3 s or less.
- One HTTP 429, 502, or 503 on any segment ends the download and discards everything fetched so far. Only connection errors and short bodies are retried.
- v0.3.3 prints nothing between "Downloading video" and the end of the track.

### Measurements

Synthetic HTTPS (HTTP/2) server on localhost, 1 MB video and 100 KB audio segments, 50 ms before each response. Seconds, 2 or 3 runs, spread below 3%. The parallel columns come from a throwaway prototype.

| Server behaviour | Segments per track | v0.3.3 | 4 jobs | 8 jobs | 16 jobs |
| --- | --- | --- | --- | --- | --- |
| No rate limit | 100 | 10.5 | 2.8 | 1.4 | 0.8 |
| 2 MB/s per response | 40 | 26.2 | 6.6 | 3.3 | 1.7 |
| 10 MB/s shared link | 100 | 23.7 | 12.1 | 11.3 | 11.1 |
| 2 MB/s shared link | 20 | 13.7 | 11.1 | 11.1 | not run |

The implementation matches the prototype. Without a rate limit it takes 2.8 s, 1.5 s, and 0.9 s with 4, 8, and 16 jobs, and 10.4 s with 1 job.

Not measured: a real Vimeo CDN. Its per-response speed and its tolerance for parallel requests are unknown.

## Decision

Rebuild the part between the manifest and the finished track files. Keep the language, the input, the existing options, and the code that publishes output without overwriting files.

```
manifest JSON -> plan -> fetch -> mux (FFmpeg, --combine only) -> publish
```

### Plan

- A pure function turns the manifest, its final URL, and the track selection into a plan, or returns an error.
- A plan lists the output tracks. A track has its init bytes and its segments. A segment has a URL, an exact size, and an offset in the track file.
- All validation happens here, once. The current code resolves URLs and sizes twice: in `ValidateForDownload` and again while downloading.
- No file is created and no segment is requested before the plan is complete.

### Fetch

- Video and audio segments go into one queue, served by a fixed number of workers (`--jobs`, default 4).
- A worker writes straight to the segment's own range in the staged track file. Sizes are known in advance, so no ordering, reassembly, or per-segment staging file is needed.
- Invariant: a worker never writes outside its range. A longer response is an error, and its extra bytes are not written.
- A segment is complete only when exactly its size was written. A retry rewrites the same range from the start.
- Retried: connection errors, short bodies, and HTTP 408, 429, 500, 502, 503, 504.
- Retries are bounded. Each segment gets 5 attempts in total, with exponential backoff and jitter up to 10 s between attempts. A `Retry-After` of up to 60 s raises the wait to at least that long; a longer one ends the retries.
- Running out of attempts is a permanent error. It reports the last cause and the number of attempts.
- Not retried: other HTTP errors, HTML bodies, oversized bodies, and local write errors.
- The first permanent error cancels the other workers. The command reports that error, not the cancellations it caused.
- Track files are published only after every segment is complete, as today.

### Command line

- Existing options and output file names keep working.
- Added: `-j, --jobs N`, named after `make -j`.
- Added: the manifest URL as a positional argument. `-i` stays as an alias.
- Changed: progress and errors go to stderr. Stdout stays empty.
- Progress shows the bytes of complete segments out of the known total. It is redrawn only when stderr is a terminal; otherwise the total is printed once.

### Go API

- The `vimeo` package moves to `internal/`. The README documents only a command, and the package carries paired functions with and without a context for callers that are not known to exist.
- This breaks any program that imports `github.com/akiomik/vimeo-dl/vimeo`.

## Alternatives

| Option | Result |
| --- | --- |
| Add goroutines to the current loops | Rejected. Segments are appended to a stream, so parallel results need reordering on top of the existing staging code. Writing at known offsets removes both. |
| Rewrite from scratch, or in another language | Rejected. The time is spent waiting for the network. Manifest validation and publishing were reworked in v0.3.1 and v0.3.2 and do not cause the problem. |
| Wrap yt-dlp | Rejected. It adds a Python dependency to a single binary, and it starts from a page URL, not a JSON manifest. |
| Request whole files instead of byte ranges | Rejected. It is not known to work for every manifest. |

## Out of scope

- Finding the manifest from a video page, signing in, cookies, and DRM.
- HLS (`.m3u8`) input.
- Resuming a failed run. Signed URLs change between runs, so resuming needs its own rule for matching old data to a new manifest. Fixed offsets leave room to add it.
- Muxing without FFmpeg.

## Order of work

1. Done (#104): retry transient HTTP statuses in the current code. This is a bug fix and can ship alone as a patch release.
2. Done: introduce the plan, replace the sequential download with the worker queue, add `--jobs`, and move the package to `internal/`.
3. Done: add progress and the positional argument, and move messages to stderr.
4. Release as 0.4.0. In this project `x` in `0.x.y` marks breaking changes.

## Acceptance

- A server that always answers 503 ends the command after the last attempt, with that status in the message.
- The track files are byte-identical for 1, 4, and 16 jobs on the synthetic server, including when responses are delayed, truncated, or fail once.
- An oversized response never changes a neighbouring range.
- The table above is measured again with the real implementation. A result close to the v0.3.3 column means the queue is not working and blocks the release.
- On a real video, before the release: 1, 4, and 8 jobs finish, and the time and the number of 429 responses are recorded. The default is lowered if 4 jobs are throttled.

## Open questions

- Whether the command may add `base64_init=1` and `query_string_ranges=1` itself when they are missing. The README asks users to do it. It has to be tried on a real signed URL first.
- Whether a 403 in the middle of a download means an expired URL. If it does, the message should say so.
