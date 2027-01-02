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

Measured on 2027-01-02 on a real Vimeo CDN, with one public video of 312.7 s:

| Size | 1 job | 4 jobs | 8 jobs |
| --- | --- | --- | --- |
| 756 MB | 70.2 | 75.6, 67.2 | 67.3 |
| 30 MB | 48.5 (first run), 4.7 | 3.6, 2.8 | not run |

- No request failed or was repeated, none returned 429, and all outputs of one size were identical.
- The large file reached 10 to 11 MB/s with any number of jobs, so the connection or the server limits it and more jobs do not help.
- The small file, where waiting takes a larger share, was faster with 4 jobs.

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
- On a real video, before the release: 1, 4, and 8 jobs finish, and the time and the number of 429 responses are recorded. The default is lowered if 4 jobs are throttled. Done: nothing was throttled, and the default stays at 4.

## Open questions

- Whether the command may add `base64_init=1` and `query_string_ranges=1` itself when they are missing. The README asks users to do it. One real video worked without them on 2027-01-02, with the same output. Others have not been tried.
- Whether a 403 in the middle of a download means an expired URL. If it does, the message should say so.

# After 0.4.0: resuming and combining without FFmpeg

Status: released as 0.5.0 on 2027-01-02.

## Resuming a download

### Problem

- A download that stops halfway loses everything: an expired signed URL, a lost connection, Ctrl-C, or a crash.
- A new manifest URL has different signatures, so old data cannot be matched by URL.

### Behaviour

- Running the command again with the same output name continues the download. The manifest URL may be a new one.
- There is no new option. The state is deleted with the directory `NAME.part`.
- HTTP 401, 403, and 410 say that the URL may have expired and that a new one continues the download.

### Design

- `NAME.part/` next to the output replaces the randomly named staging directory. It holds the track files and a text file `state`.
- First line of `state`: the plan digest. It is the SHA-256 of the manifest's `clip_id` and, for each track, its kind, its `id`, the init bytes, and every segment size in order. URLs, CDN hosts, and signatures are left out.
- The IDs say which encoding of which video it is. Init bytes and sizes alone describe the format, and two different videos could share them. If Vimeo changed an ID between two manifests, the command would refuse to continue, not mix data.
- Each complete segment appends one line: track kind, segment number, and the SHA-256 of its bytes. The hash is computed while the segment is written.
- On start, every listed segment is read back and compared with its hash. A match is kept. Anything else is fetched again. This covers a cut last line, data that did not reach the disk before a power loss, and edited files, without calling `fsync` per segment.
- A digest that does not match is an error that names the directory. Nothing is deleted or overwritten. It happens when the output name is reused for another video or another quality.
- `NAME.part` is removed after the outputs are published, or when a run ends without one complete segment. Otherwise it is kept, and the command says so.
- One run owns the directory from opening `state` until the outputs are published and the directory is removed. It holds an operating system lock on `state`, which ends with the process, so a crash leaves nothing to clean up. A second run with the same name stops with an error.
- The lock uses only the standard library: `flock` on Unix, and a file opened without sharing on Windows. On a file system without locks, the run continues without one.
- Changed: interrupting the command no longer removes all staged files.

### Compared with yt-dlp

- yt-dlp keeps `NAME.part` and `NAME.ytdl`. The latter holds the number of the last appended fragment, and the next run continues from it for any URL with the same output name.
- It does not check that the new URL is the same media. This design checks it, because reusing a name for another quality would otherwise join two encodings into one broken file.

## Combining without FFmpeg

### Problem

- `--combine` is what most users want, and it fails without a separate FFmpeg installation. It also brings `--ffmpeg-path`, the lookup rules for Windows, and a second Docker image.
- FFmpeg only copies here (`-c copy`). The inputs are always one fragmented MP4 video track and one fragmented MP4 audio track.

### How other tools do it

| Tool | Combining |
| --- | --- |
| yt-dlp | Requires FFmpeg to merge. Without it, the default format changes to one file that already has both tracks. The project publishes its own FFmpeg builds. |
| N_m3u8DL-RE | Calls an external FFmpeg, or mkvmerge for MKV. |
| lux, Streamlink | Call an external FFmpeg. |
| OBS Studio | Its own MP4 writer in C, about 3,000 lines, with encoders, chapters, and recovery. |
| mp4ff (Go library) | Reads and writes MP4 boxes. Its example joins two tracks into fragments, not into a regular MP4. |

- The tools that need FFmpeg accept many containers and codecs. This one has a single input format.

### Design

- `internal/mp4` has one function: two fragmented track files in, one MP4 out. It uses only the standard library.
- It reads the `moof` boxes into a list of samples, writes one `moov` with the sample tables in front, and copies the sample bytes, interleaved by time. Nothing is decoded.
- The codec description (`stsd`) is copied as it is, so the code does not depend on the codec.
- Edit lists are kept: they cut the priming samples of AAC and Opus and place a track that starts late. A last duration of zero, which fragmented files use because the length is not known yet, is filled in.
- The roll distance of audio, which a player needs for a clean start after seeking, is kept for the whole track. Other sample groups are dropped.
- AAC without a roll distance gets one of -1, as FFmpeg does. Without it, [players by Apple assume 2112 priming samples](https://developer.apple.com/documentation/quicktime-file-format/historical_solution_implicit_encoder_delay) and drop 44 ms of sound, on top of what the edit list leaves out.
- Edits and track durations use the timescale of the audio samples and are rounded up. The header of a Vimeo video counts in frames (1/24 s), which is too coarse for the end of the audio.
- Anything unexpected is an error before the output is published: encrypted media, more than one track per file, overlapping fragments, a first fragment that does not start at zero, or samples outside the file. The message says that running without `--combine` keeps the separate files.
- `--combine` stops using FFmpeg. `--ffmpeg-path` is accepted, does nothing, and prints that it is deprecated.
- The Docker image no longer contains FFmpeg, and the Nix package no longer depends on it.

### Evidence

- The implementation, about 800 lines, was compared with `ffmpeg -c copy` on generated files: H.264 with and without B-frames, H.265, AV1, and VP9 video with AAC or Opus audio.
- For AAC, every packet has the same time, size, and hash, and every decoded frame is identical.
- Three differences, where this code follows the input and FFmpeg does not: the Opus start delay (6.5 ms), the offset of a video that starts after the audio (33 ms in the test), and the first display time of a track that has composition offsets but no edit list.
- A real Vimeo video of 756 MB, on 2027-01-02, showed two faults that the generated files hid, because FFmpeg writes their headers with a timescale of 1/1000 s: the last 17 ms of sound were cut, and a player by Apple dropped 2112 more samples than with the file from FFmpeg. Both are fixed, and tests cover them. Resuming that video after 31 minutes with a new URL gave a file identical to an uninterrupted download.
- Combining about 1.1 GB takes 1.3 s, and 12.3 s with FFmpeg, on the same machine.

### Alternatives

| Option | Result |
| --- | --- |
| Keep FFmpeg as a fallback | Rejected. Two ways to combine mean two behaviours to test, and a failure of the first one would be hidden. |
| Depend on mp4ff | Rejected. The sample tables still have to be built here, and the boxes to read are few. |
| Write a fragmented MP4 by joining the fragments | Rejected. It is shorter, but editors and some players handle fragmented files badly, and the output would change for current users. |
| Bundle FFmpeg | Rejected. It is larger than this tool and brings its own licence and security updates. |

## Order of work

1. Release 0.4.0 as it is.
2. Add resuming.
3. Add the built-in combining and remove FFmpeg.
4. Release both as 0.5.0. A bug found in 0.4.0 is released first, without them.

## Acceptance

- Resume: after a stop at any segment, a second run with other URLs requests only the missing segments, and the result is byte-identical to an uninterrupted run.
- Resume: a damaged track file, a cut `state` file, and a manifest for another quality never produce a wrong output.
- Resume: a second run with the same output name stops with an error while the first one is running, and continues after the first one was killed.
- Combine: packets and decoded frames equal those of `ffmpeg -c copy` for generated AAC files, from the start and after a seek.
- Combine: Opus keeps its priming cut and its roll distance.
- Combine: malformed input returns an error. It does not crash, loop, or allocate without a limit.
- On a real video, before the release: the combined file matches `ffmpeg -c copy`, and AVFoundation, which QuickTime Player and Safari use, reads it to its end. Done. VLC 3.0 played generated files. No other browser was tried.

## Answered with a real video

One public video, on 2027-01-02:

- Two manifests requested 31 minutes apart have the same IDs, init bytes, and segment sizes. If they ever differ, the command refuses to continue.
- The fragments start at time zero, and no box is rejected.

# Releasing without a check by hand

Status: accepted on 2027-01-02. The tests are in CI.

## Problem

- 0.4.0 and 0.5.0 each waited for a check by hand, on a Mac, with a real video.
- That check found two faults that CI had let through. It also needs a person, a signed URL, and 1.5 GB of downloads, so it is done once per release and not for every change.

## What CI missed, and what finds it now

The first two faults were reproduced with the old versions. For the last two, the tests below were run against the code before the fix, and they fail.

| Fault | Found by | In CI now |
| --- | --- | --- |
| #37: one HTTP 503 and the combined file has no sound (up to 0.3.0) | A user | The fetch and download tests since 0.3.1: failed audio requests are repeated or end the command. |
| The Docker image and the Nix package do not build (0.3.3) | Building them for 0.4.0 | The Packages job, since 0.4.0. |
| The last 17 ms of sound are cut (before 0.5.0) | The Mac | The comparison with FFmpeg |
| Players by Apple drop 2112 samples (before 0.5.0) | The Mac | The comparison with FFmpeg, and AVFoundation on a macOS runner |

- Neither of the last two needed a real video or a Mac. They needed an input that counts time like Vimeo does, and a comparison of everything that FFmpeg writes, not only of the packets.

## Decision

- CI decides about everything that depends on a change. A release needs a green CI and no check by hand of how the program behaves.
- The tag goes on a commit of `main` for which every job succeeded, including the macOS job. A pull request skips that job, so its green CI is not enough.
- What depends on Vimeo does not decide about a release. It can break a released version on any day, so a check on the day of the release does not prevent it.

| Checked by hand for 0.4.0 or 0.5.0 | Now |
| --- | --- |
| 1, 4, and 8 jobs finish with identical files | CI, with a local server |
| 4 jobs are faster than 1 | CI checks that the jobs run at the same time. The gain depends on the connection. |
| Stop a download, continue with another URL, compare with an uninterrupted run | CI, with the built program, which is killed or interrupted |
| Two manifests 31 minutes apart describe the same media | Vimeo. Answered once. A difference is an error, not a broken file. |
| The combined file equals `ffmpeg -c copy`: times, data, sample groups, decoded frames | CI on Linux, with six combinations of codecs and timescales. For Opus sound, where FFmpeg changes the start, the input is the reference. |
| AVFoundation reads the whole file | CI on macOS, for `main` and for a release |
| The server does not throttle 4 jobs | Vimeo. Measure again only when the default changes. |
| A URL without `base64_init=1` works | Vimeo. Answered once. An unusable answer is an error. |
| Race detector, 32-bit build, fuzzing (run by hand while developing) | CI. The fuzz test runs every week, because what it finds is a matter of luck. |
| The release files have the right version and a clean commit | The release workflow, before it publishes |

- The release workflow calls the same CI and publishes only after all of it passed.
- When a fault gets past CI, the first step is a test that fails because of it.
- Code that starts to use a part of Vimeo's data which no test input has begins with recording that part, without pictures and sound, as a test input.

### How other projects do it

| Project | Regression tests |
| --- | --- |
| [FFmpeg](https://ffmpeg.org/fate.html) | Reference files with checksums of packets and frames, and a collection of sample files. |
| [NewPipe Extractor](https://teamnewpipe.github.io/documentation/05_Mock_tests/) | CI answers requests from recorded responses, so that a change at the service does not fail it. Developers record them again by hand. |
| youtube-dl | Separate sets for the core and for downloads from real sites. A failed download does not fail CI. |
| dash-mpd (Rust) | Downloads from real servers and checks the result with FFprobe. Many of these tests are skipped in CI. |

### Time

Seconds on the runners of GitHub, from single runs on 2027-01-02. The jobs run side by side.

| Job | Before | After | Added |
| --- | --- | --- | --- |
| Linux | 26 | 107 | Installing FFmpeg 19, comparing and the race detector 24, 32-bit tests 18 |
| Packages | 103 | 103 | Nothing |
| Windows | 64 | 39 | Two process tests, below 1. It is faster because of what was cached. |
| macOS | - | 40 to 49 | All of it; 16 of it compile and run the AVFoundation check |

- A pull request takes about 2 minutes, as before. The tests for the command take 3 s on a developer's machine.
- The macOS job runs for `main`, every week, and for a release, and not for pull requests. Its wait for a runner was between 0 and more than 15 minutes on that day, after which GitHub gives up. The fault that it finds also fails on Linux.
- A release that could not get a macOS runner publishes nothing and can be started again.

### Alternatives

| Option | Result |
| --- | --- |
| Keep the check by hand for every release | Rejected. It finds a fault only after the merge, and what it found does not need it. |
| Download a real video in CI | Rejected. It needs a signed URL from a web page, and it fails when Vimeo or the network does, whatever the change is. |
| Download a real video every week, as a watch | Rejected for now. It has the same needs, and a change at Vimeo that matters shows as an error to the users, because the command refuses what it does not know. |
| Store FFmpeg's results instead of running FFmpeg | Kept for one pair of files, which also covers Windows. For all six it is more to maintain, and it would hide a change in FFmpeg. |
| Play the file in VLC and browsers in CI | Rejected for now. They have shown no fault that FFmpeg and AVFoundation did not. |

### What remains

- The test inputs count time like the files from Vimeo and have the same edit list. The rest of the structure of a real file was never recorded. Files of a kind that was not seen, for example with Opus, may differ.
- A fault that leaves times, data, sample groups, and both players unaffected is not found.
- A change at Vimeo is found by its users.
