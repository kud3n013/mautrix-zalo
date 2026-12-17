// SPDX-License-Identifier: Apache-2.0

// Bounded Sync V2 payload decompression (zstd / gzip / zlib / raw passthrough).
//
// The format follows ctdozlite's docs/re-notes/45_phone_sync_v2_protocol.md and
// docs/adr/0004-pure-rust-sync-v2-crypto.md; the sniffing and limit semantics are
// ported from ctdozlite's try_decompress_sync_payload_* (src/sync_proto.rs) and
// decode_and_persist_sync_v2_plaintexts_blocking (src/history_sync.rs).

package phonesync

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

// MaxDecompressedBytes caps a single decompressed Sync V2 payload (64 MiB).
const MaxDecompressedBytes = 64 << 20

// zstdMaxWindow matches libzstd's default ZSTD_WINDOWLOG_LIMIT_DEFAULT (2^27):
// frames demanding a larger window fail to decode and fall back to raw, as in ctdozlite.
const zstdMaxWindow = 1 << 27

var errDecompressLimit = errors.New("decompressed payload exceeds limit")

// readBounded reads at most max+1 bytes; errDecompressLimit if more than max,
// or the stream error (treated as "not compressed" by the caller).
func readBounded(r io.Reader, max int) ([]byte, error) {
	out, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, err
	}
	if len(out) > max {
		return nil, errDecompressLimit
	}
	return out, nil
}

func tooLargeRaw(max int) error {
	return fmt.Errorf("sync payload exceeds size limit (%d bytes)", max)
}

// TryDecompress sniffs zstd (28 b5 2f fd), gzip (1f 8b) or zlib (0x78 ..) and
// decompresses with an output cap of max bytes. Unrecognized or undecodable
// input is passed through unchanged. It errors if a compressed stream expands
// beyond max, or if the passthrough input itself is larger than max.
// On passthrough the returned slice is buf itself (not a copy).
func TryDecompress(buf []byte, max int) ([]byte, error) {
	if max < 0 {
		max = 0
	}
	switch {
	case len(buf) >= 4 && buf[0] == 0x28 && buf[1] == 0xb5 && buf[2] == 0x2f && buf[3] == 0xfd:
		dec, err := zstd.NewReader(bytes.NewReader(buf),
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxWindow(zstdMaxWindow),
		)
		if err == nil {
			out, rerr := readBounded(dec, max)
			dec.Close()
			if rerr == nil {
				return out, nil
			}
			if errors.Is(rerr, errDecompressLimit) {
				return nil, fmt.Errorf("sync zstd payload exceeds decompression limit (%d bytes)", max)
			}
		}
		if len(buf) > max {
			return nil, tooLargeRaw(max)
		}
		return buf, nil
	case len(buf) >= 2 && buf[0] == 0x1f && buf[1] == 0x8b:
		gz, err := gzip.NewReader(bytes.NewReader(buf))
		if err == nil {
			gz.Multistream(false) // flate2::read::GzDecoder reads a single member
			out, rerr := readBounded(gz, max)
			if rerr == nil {
				return out, nil
			}
			if errors.Is(rerr, errDecompressLimit) {
				return nil, fmt.Errorf("sync gzip payload exceeds decompression limit (%d bytes)", max)
			}
		}
		if len(buf) > max {
			return nil, tooLargeRaw(max)
		}
		return buf, nil
	case len(buf) >= 2 && buf[0] == 0x78:
		zr, err := zlib.NewReader(bytes.NewReader(buf))
		if err == nil {
			out, rerr := readBounded(zr, max)
			_ = zr.Close()
			if rerr == nil {
				return out, nil
			}
			if errors.Is(rerr, errDecompressLimit) {
				return nil, fmt.Errorf("sync zlib payload exceeds decompression limit (%d bytes)", max)
			}
		}
	}
	if len(buf) > max {
		return nil, tooLargeRaw(max)
	}
	return buf, nil
}

// JoinPlaintexts reproduces ctdozlite's plaintext assembly: every non-empty
// decrypted chunk is decompressed (or passed through) within the remaining
// budget and concatenated; the concatenation is then decompressed once more.
// The total never exceeds max. An all-empty input returns (nil, nil).
func JoinPlaintexts(chunks [][]byte, max int) ([]byte, error) {
	if max < 0 {
		max = 0
	}
	var parts []byte
	for _, chunk := range chunks {
		if len(chunk) == 0 {
			continue
		}
		remaining := max - len(parts)
		if remaining < 0 {
			remaining = 0
		}
		unpacked, err := TryDecompress(chunk, remaining)
		if err != nil {
			return nil, err
		}
		if len(parts)+len(unpacked) > max {
			return nil, fmt.Errorf("total sync payload size exceeds limit (%d bytes)", max)
		}
		if parts == nil {
			parts = make([]byte, 0, len(unpacked))
		}
		parts = append(parts, unpacked...)
	}
	if len(parts) == 0 {
		return nil, nil
	}
	return TryDecompress(parts, max)
}
