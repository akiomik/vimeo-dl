# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

For `0.x.y` releases, `x` increases for breaking changes, while `y` increases for compatible changes and bug fixes.

## [Unreleased]

### Fixed

- `--combine` stops with an error when a track has no header (`tkhd`). It wrote a file that does not play before. No video from Vimeo is known to have this.

## [0.5.0] - 2027-01-02

This release continues unfinished downloads, and `--combine` works without FFmpeg. The existing options keep working. A build that uses the Docker target `no-ffmpeg` has to remove it.

### Added

- Continue an unfinished download when the command runs again with the same output name, also with a new manifest URL. The data is kept in `NAME.part`.

### Changed

- Keep the downloaded data when the command fails or is interrupted. It was removed before.
- `--combine` no longer needs FFmpeg. The samples are copied without converting them, as before. The timing now always follows the original tracks. For example, a video that starts after the audio keeps its delay, and Opus audio keeps its exact start.
- The Docker image has one variant, without FFmpeg. The build target `no-ffmpeg` is gone.
- Say that the URL may have expired when the server answers HTTP 401, 403, or 410.

### Deprecated

- `--ffmpeg-path` is accepted but does nothing.

## [0.4.0] - 2027-01-02

This release downloads several segments at the same time. The existing options keep their meaning. Scripts that read the messages on standard output, and Go code that imports the `vimeo` package, need a change.

### Added

- Add `-j`, `--jobs` to set how many media requests run at the same time.
- Accept the manifest URL as an argument: `vimeo-dl URL`. `-i`, `--input` keeps working.
- Show how much of the download is complete, and the names of the saved files.

### Changed

- Download up to 4 segments at the same time, across video and audio, instead of one after another.
- Write progress and errors to standard error instead of standard output.
- **Breaking:** The Go package `github.com/akiomik/vimeo-dl/vimeo` is now internal. Only the command is supported.

### Fixed

- Retry a media segment after a temporary HTTP error (408, 429, 500, 502, 503, 504) instead of discarding the whole download. Each segment gets up to 5 attempts with growing delays, and a `Retry-After` of up to 60 seconds is respected.
- Build the Docker image and the Nix package with Go 1.27.5. Both stopped building in v0.3.3, because `go.mod` required a newer Go than they used.

## [0.3.3] - 2026-12-11

This release rebuilds vimeo-dl with Go 1.27.5 to fix vulnerabilities in the Go standard library that the v0.3.2 binaries carry. Nothing else changes.

### Security

- Build with Go 1.27.5, which fixes vulnerabilities in the standard library's `net/http` and `encoding/json` that the HTTP client reaches (GO-2026-6859, GO-2026-7038, GO-2026-7049, GO-2026-7051, GO-2026-7052).

## [0.3.2] - 2026-10-24

### Fixed

- Limit FFmpeg error output retained in memory while combining media.
- Stop downloads and FFmpeg on interruption, clean up staged files, and bound individual HTTP requests with a configurable timeout.

### Security

- Bound resolved segment URLs from JSON manifests before downloading media.
- Reject control characters in manifest-derived output names.

## [0.3.1] - 2026-10-24

### Fixed

- Allow `--combine` to use an explicitly selected FFmpeg executable when current-directory lookup is rejected.
- Retry interrupted or truncated JSON media segments without duplicating partial bytes in the output.
- Handle the inclusive length of range-qualified JSON segments and reject missing or inconsistent segment sizes before downloading.
- Report HTTP and HTML responses clearly when a JSON manifest or media segment cannot be fetched.
- Reject repeated segment URLs and invalid initialization data before downloading, with guidance for the required manifest query parameters.
- Verify known segment sizes and resolve segment URLs against the final manifest URL after redirects.
- Stage segment downloads and clean up partial output after recoverable errors so failed downloads can be retried.
- Publish output without overwriting existing files even on filesystems that do not support hard links.

### Security

- Keep downloaded media owner-only on POSIX filesystems and omit signed media URLs from progress and request error messages.
- Exclude local private captures from Git and Docker build contexts.

## [0.3.0] - 2026-10-22

### Added

- Add a Nix flake for Linux and macOS builds.

### Changed

- **Breaking:** Require Go 1.27.3 or newer for source builds; release binaries require macOS 13 or newer.
- Use `go install ...@latest` in the installation instructions.
- Update Docker images to Alpine 3.24 and FFmpeg 9.0.2.
- Update the Nix package to nixpkgs 26.05 and Go 1.27.3.
- Update Cobra to 1.10.2 and pflag to 1.0.10.

### Fixed

- Show the release version in `--version` instead of the stale `0.1.0`; local builds now show `dev`.
- Restore publishing from version tags with GoReleaser.

### Security

- Build release and Docker binaries with patched Go 1.27.3.

## [0.2.0] - 2023-11-22

### Added

- Add Docker images for running with or without FFmpeg.
- Add `--output-file-name` to choose the output file name.

### Changed

- Update installation instructions and use Staticcheck for linting.

## [0.1.0] - 2022-11-03

### Added

- Add Windows release binaries.

### Changed

- Build with Go 1.19.

## [0.0.3] - 2022-01-13

### Added

- Add the Apache 2.0 license file.

### Changed

- Build with Go 1.16.

## [0.0.2] - 2022-01-13

### Added

- Add `--combine` to merge downloaded video and audio with FFmpeg.
- Add automated binary releases with GoReleaser.

### Fixed

- Improve error messages.

## [0.0.1] - 2020-07-27

### Added

- Initial release of the Vimeo video downloader.

[Unreleased]: https://github.com/akiomik/vimeo-dl/compare/v0.5.0...main
[0.5.0]: https://github.com/akiomik/vimeo-dl/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/akiomik/vimeo-dl/compare/v0.3.3...v0.4.0
[0.3.3]: https://github.com/akiomik/vimeo-dl/compare/v0.3.2...v0.3.3
[0.3.2]: https://github.com/akiomik/vimeo-dl/compare/v0.3.1...v0.3.2
[0.3.1]: https://github.com/akiomik/vimeo-dl/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/akiomik/vimeo-dl/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/akiomik/vimeo-dl/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/akiomik/vimeo-dl/compare/v0.0.3...v0.1.0
[0.0.3]: https://github.com/akiomik/vimeo-dl/compare/v0.0.2...v0.0.3
[0.0.2]: https://github.com/akiomik/vimeo-dl/compare/v0.0.1...v0.0.2
[0.0.1]: https://github.com/akiomik/vimeo-dl/releases/tag/v0.0.1
