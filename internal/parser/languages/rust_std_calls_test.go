package languages

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestRustCapturedDisplayDispatch(t *testing.T) {
	result, err := NewRustExtractor().Extract("lib.rs", []byte(`use std::fmt;
use log::warn;
struct Failure;
impl fmt::Display for Failure {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result { out.write_str("failure") }
}
fn work() -> Result<(), Failure> { Err(Failure) }
fn report() {
    match work() { Err(failure) => { warn!("error: {failure}"); }, Ok(()) => () }
}
fn debug_only() {
    match work() { Err(failure) => { warn!("error: {failure:?}"); }, Ok(()) => () }
}
fn literal_only() {
    match work() { Err(failure) => { warn!("error: {{failure}}"); }, Ok(()) => () }
}
fn shadowed_error() {
    match work() { Err(failure) => { let failure = "unrelated"; warn!("error: {failure}"); }, Ok(()) => () }
}
fn token_only() {
    match work() { Err(failure) => { stringify!("error: {failure}"); }, Ok(()) => () }
}`))
	require.NoError(t, err)
	requireRustStdCallers(t, result.Edges, "lib.rs::Failure.fmt", "lib.rs::report")
}

func TestRustReadDelegationDispatch(t *testing.T) {
	result, err := NewRustExtractor().Extract("lib.rs", []byte(`use std::io::{BufRead, BufReader, Read, Write};
struct Socket;
impl Read for Socket {
    fn read(&mut self, data: &mut [u8]) -> std::io::Result<usize> { Ok(data.len()) }
}
impl Write for Socket {
    fn write(&mut self, data: &[u8]) -> std::io::Result<usize> { Ok(data.len()) }
    fn flush(&mut self) -> std::io::Result<()> { Ok(()) }
}
struct Other;
impl Read for Other {
    fn read(&mut self, _: &mut [u8]) -> std::io::Result<usize> { Ok(0) }
}
fn send() {
    let mut socket = Socket {};
    exchange(&mut socket);
}
fn exchange(stream: &mut (impl Read + Write)) { read_response(stream); }
fn read_response(reader: &mut impl Read) {
    let mut reader = BufReader::new(reader).take((0x64u64));
    response_line(&mut reader);
}
fn response_line(reader: &mut impl BufRead) {
    let _ = reader.read_until(b'\n', &mut Vec::new());
}
fn never_reads(_: &mut impl Read) {}
mod foreign {
    pub struct BufReader;
    impl BufReader {
        pub fn new<T>(_: T) -> Self { Self }
        pub fn read_until(&mut self, _: u8, _: &mut Vec<u8>) {}
    }
}
fn unrelated_reader(reader: &mut impl Read) {
    use foreign::BufReader;
    let mut wrapped = BufReader::new(reader);
    wrapped.read_until(b'x', &mut Vec::new());
}
fn does_not_use_std_reader() {
    let mut socket = Socket {};
    unrelated_reader(&mut socket);
}
fn no_read_at_zero_limit(reader: &mut impl Read) {
    let mut wrapped = BufReader::new(reader).take(0);
    response_line(&mut wrapped);
}
fn no_read_at_typed_zero(reader: &mut impl Read) {
    let mut wrapped = BufReader::new(reader).take(0u64);
    response_line(&mut wrapped);
}
fn no_read_at_parenthesized_zero(reader: &mut impl Read) {
    let mut wrapped = BufReader::new(reader).take((0));
    response_line(&mut wrapped);
}
fn unknown_limit(reader: &mut impl Read, limit: u64) {
    let mut wrapped = BufReader::new(reader).take(limit);
    response_line(&mut wrapped);
}
fn unused_socket() {
    let mut socket = Socket {};
    never_reads(&mut socket);
    no_read_at_zero_limit(&mut socket);
    no_read_at_typed_zero(&mut socket);
    no_read_at_parenthesized_zero(&mut socket);
    unknown_limit(&mut socket, 0);
}`))
	require.NoError(t, err)
	requireRustStdCallers(t, result.Edges, "lib.rs::Socket.read", "lib.rs::send")
	requireRustStdCallers(t, result.Edges, "lib.rs::Other.read")
}

func requireRustStdCallers(t *testing.T, edges []*graph.Edge, method string, want ...string) {
	t.Helper()
	var callers []string
	for _, e := range edges {
		if e.Kind == graph.EdgeCalls && e.To == method {
			callers = append(callers, e.From)
		}
	}
	require.ElementsMatch(t, want, callers)
}

func TestRustBufferedReadDelegationNeedsBufReader(t *testing.T) {
	result, err := NewRustExtractor().Extract("lib.rs", []byte(`use std::io::{BufRead, BufReader, Read};
struct Socket;
impl Read for Socket {
    fn read(&mut self, _: &mut [u8]) -> std::io::Result<usize> { Ok(0) }
}
impl BufRead for Socket {
    fn fill_buf(&mut self) -> std::io::Result<&[u8]> { Ok(b"x\n") }
    fn consume(&mut self, _: usize) {}
}
fn consume_line(reader: &mut impl BufRead) {
    let _ = reader.read_line(&mut String::new());
}
fn consume_until(reader: &mut impl BufRead) {
    let _ = reader.take(10).read_until(b'\n', &mut Vec::new());
}
fn forward_line(reader: &mut impl BufRead) { consume_line(reader); }
fn no_read_through_bare_bufread() {
    let mut socket = Socket {};
    consume_line(&mut socket);
    consume_until(&mut socket);
    forward_line(&mut socket);
}
fn read_through_buffered_wrapper() {
    let mut socket = Socket {};
    let mut wrapped = BufReader::new(&mut socket);
    forward_line(&mut wrapped);
}
fn read_through_buffered_take() {
    let mut socket = Socket {};
    let mut wrapped = BufReader::new(&mut socket).take(10);
    consume_until(&mut wrapped);
}
fn direct_read(reader: &mut impl BufRead) { let _ = reader.read(&mut [0u8]); }
fn read_on_bufread_uses_read() {
    let mut socket = Socket {};
    direct_read(&mut socket);
}`))
	require.NoError(t, err)
	requireRustStdCallers(t, result.Edges, "lib.rs::Socket.read", "lib.rs::read_through_buffered_wrapper", "lib.rs::read_through_buffered_take", "lib.rs::read_on_bufread_uses_read")
}
