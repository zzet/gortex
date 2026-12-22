package languages

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRustReadDelegationNamedTakeLimit(t *testing.T) {
	for _, tc := range []struct {
		name, declarations, local, limit string
		links                            bool
	}{
		{name: "positive const product", declarations: "const LIMIT: u64 = 64 * 1024;", limit: "LIMIT", links: true},
		{name: "positive const literal", declarations: "const LIMIT: u64 = (0x1_000u64);", limit: "(LIMIT)", links: true},
		{name: "zero const", declarations: "const LIMIT: u64 = 0;", limit: "LIMIT"},
		{name: "zero product", declarations: "const LIMIT: u64 = 64 * 0;", limit: "LIMIT"},
		{name: "overflow", declarations: "const LIMIT: u64 = 18_446_744_073_709_551_615 * 2;", limit: "LIMIT"},
		{name: "unsupported expression", declarations: "const LIMIT: u64 = 2 - 2;", limit: "LIMIT"},
		{name: "indirect const", declarations: "const BASE: u64 = 1; const LIMIT: u64 = BASE;", limit: "LIMIT"},
		{name: "qualified const", declarations: "mod other { pub const LIMIT: u64 = 0; } const LIMIT: u64 = 1;", limit: "other::LIMIT"},
		{name: "imported const", declarations: "mod other { pub const LIMIT: u64 = 1; } use other::LIMIT;", limit: "LIMIT"},
		{name: "conditional const", declarations: "#[cfg(any())]\n// not an unconditional declaration\nconst LIMIT: u64 = 1;", limit: "LIMIT"},
		{name: "multiple definitions", declarations: "#[cfg(test)] const LIMIT: u64 = 1; #[cfg(not(test))] const LIMIT: u64 = 0;", limit: "LIMIT"},
		{name: "local zero const shadows module const", declarations: "const LIMIT: u64 = 1;", local: "const LIMIT: u64 = 0;", limit: "LIMIT"},
		{name: "local import shadows module const", declarations: "mod other { pub const LIMIT: u64 = 0; } const LIMIT: u64 = 1;", local: "use other::LIMIT;", limit: "LIMIT"},
		{name: "statement macro may shadow the limit", declarations: "const LIMIT: u64 = 1; macro_rules! shadow { () => { const LIMIT: u64 = 0; }; }", local: "shadow!();", limit: "LIMIT"},
		{name: "dynamic limit", declarations: "fn compute_limit() -> u64 { 0 }", local: "let limit = compute_limit();", limit: "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := NewRustExtractor().Extract("lib.rs", []byte(`use std::io::{BufRead, BufReader, Read};
struct Socket;
impl Read for Socket {
    fn read(&mut self, data: &mut [u8]) -> std::io::Result<usize> { Ok(data.len()) }
}
`+tc.declarations+`
fn send() { let mut socket = Socket {}; read_response(&mut socket); }
fn read_response(reader: &mut impl Read) {
    `+tc.local+`
    let mut wrapped = BufReader::new(reader).take(`+tc.limit+`);
    let _ = wrapped.read_until(b'\n', &mut Vec::new());
}`))
			require.NoError(t, err)
			if tc.links {
				requireRustStdCallers(t, result.Edges, "lib.rs::Socket.read", "lib.rs::send")
			} else {
				requireRustStdCallers(t, result.Edges, "lib.rs::Socket.read")
			}
		})
	}
}

func TestRustNamedReadLimitKeepsBufferedProvenance(t *testing.T) {
	result, err := NewRustExtractor().Extract("lib.rs", []byte(`use std::io::{BufRead, BufReader, Read};
const LIMIT: u64 = 10 * 1024;
struct Socket;
impl Read for Socket {
    fn read(&mut self, _: &mut [u8]) -> std::io::Result<usize> { Ok(0) }
}
impl BufRead for Socket {
    fn fill_buf(&mut self) -> std::io::Result<&[u8]> { Ok(b"x\n") }
    fn consume(&mut self, _: usize) {}
}
fn read_until(reader: &mut impl BufRead) {
    let _ = reader.take(LIMIT).read_until(b'\n', &mut Vec::new());
}
fn bare() {
    let mut socket = Socket {};
    read_until(&mut socket);
}
fn wrapped() {
    let mut socket = Socket {};
    let mut buffered = BufReader::new(&mut socket);
    read_until(&mut buffered);
}`))
	require.NoError(t, err)
	requireRustStdCallers(t, result.Edges, "lib.rs::Socket.read", "lib.rs::wrapped")
}
