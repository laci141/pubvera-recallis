# Changelog

All notable changes to Recallis are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-29

### Changed

- The MCP instructions, tool descriptions, notices and error messages state facts only and no longer tell the model what to do.

## 2026-12-22

### Changed

- The daily limit message says when the limit resets and that all Pubvera apps share it.
- Other refused requests show the server's message under "Not available".

### Fixed

- The image build no longer reuses a cached package layer, so security fixes such as busybox 1.37.0-r35 are installed.

### Removed

- Texts about plans and upgrades: Pubvera is free.
