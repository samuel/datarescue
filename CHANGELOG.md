# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- `fstool` recognizes Nintendo Wii disc images from their header and reports
  them as unsupported. Their partitions are AES-encrypted and hold Nintendo's
  FST filesystem, so this is detection only and reading is not supported.
