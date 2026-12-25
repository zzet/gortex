#!/bin/bash
# Rust, small projects: what happens to the calls with a path (Type::name(), module::name()) of files that nobody touched when other files are saved (#3050)?
# Per project and save: every call with its target before the save, after it and in a new index of the same files. Three rounds, each in its own store, with quiet time between the saves.
# Versions: v0.64.14, c24e58779, 42702e1c5 (the last commit before links get their target back) and the commit under test (HEAD^).
#
# Rule, written down before any data. At rest after a save, summed over the three rounds, call by call, the commit under test compared with c24e58779:
#   step back 1: a call that leads to its right function in fewer rounds than with c24e58779,
#   step back 2: a call that leads to a wrong function in more rounds than with c24e58779. (Wrong before and wrong after, but another function: listed, no step back.)
#   step back 3: a call that leads to its right function in fewer rounds than with 42702e1c5.
# No step back may occur. The projects A1, A2, A5, B4b and D only print their rows. C3, B3b, C6b, C9d and G3d are known differences to v0.64.14 or c24e58779 and accepted; they are listed, but don't count.
# On purpose: calls follow a type into another file; pool.rs and pool/mod.rs are the same module.
# On purpose, so listed and no step back: a call with two candidates stays open where it used to lead to the only one that had been read, if that one was wrong.
# Gain: in the projects G (call before its function, function gone and back, type moved in both orders) every call with a path that a new index links to its right function should lead there after the last save too.
# "Right" is what Rust does, written next to every call for every state; "none" means that no function of the project is right, "-" that the code is not valid there, so nothing is judged.
set -uo pipefail
work=${RUNNER_TEMP:-/tmp}/m; mkdir -p "$work/dl"
new=$(git rev-parse HEAD^); base=c24e587799cc1f4431eec11e47e4d6da2ecfe00c; before=42702e1c5b1cafd4b6155607f1d2082beccfb708
echo "commit under test: $new $(git log -1 --format=%s "$new" | cut -c1-90)"
for c in "$base" "$before"; do git merge-base --is-ancestor "$c" "$new" || { echo "RESULT BAD ${c:0:9} is not in the commit under test"; exit 1; }; done
git grep -q "func .*[sS]eed" "$new" -- internal/resolver/rust_scope_seed.go || { echo "RESULT BAD the complete reads are not in the commit under test"; exit 1; }
git grep -q "func .*followParkedRustCall" "$new" -- internal/resolver/ || { echo "RESULT BAD calls that follow a moved type are not in the commit under test"; exit 1; }
git grep -q "func .*linkFormerTarget" "$new" -- internal/resolver/ || { echo "RESULT BAD links that get their target back are not in the commit under test"; exit 1; }
git log --oneline "$base..$new" | cut -c1-120 | sed -n 1,30p
cat > "$work/projects.py" <<'PY'
import collections, concurrent.futures, json, os, pathlib, re, shutil, sqlite3, subprocess, sys, time, traceback, urllib.request
P, C = pathlib.Path, collections.Counter
ROUNDS, QUIET = int(os.environ.get('ROUNDS', '3')), 8
LATER, GONE = '// later\n', '// gone\n'
PROJECTS = []


def say(*a):
    print(*a, flush=True)


def package(name, *needs):
    return f'[package]\nname = "{name}"\nversion = "0.1.0"\nedition = "2021"\n' + ('\n[dependencies]\n' + ''.join(f'{n} = {{ path = "{p}" }}\n' for n, p in needs) if needs else '')


def workspace(*members):
    return '[workspace]\nresolver = "2"\nmembers = [' + ', '.join(f'"{m}"' for m in members) + ']\n'


def project(key, title, files, saves, calls, judged=True, base='app/src/', more=None):
    """files: at the start. saves: what each one writes, None removes the file. calls: (file:line, name, right function per state, with a path or plain)"""
    full = lambda d: {base + f: t for f, t in d.items()}
    files = {**({'app/Cargo.toml': package('app')} if base else {}), **full(files), **(more or {})}
    rows = []
    for place, name, right, *kind in calls:
        right = right if isinstance(right, list) else [right] * (len(saves) + 1)
        assert len(right) == len(saves) + 1, (key, place, name)
        rows.append((base + place, name, [r if r in ('none', '-') else base + r for r in right], *(kind or ['path'])))
    states = [files]
    for s in map(full, saves):
        states.append({f: t for f, t in {**states[-1], **s}.items() if t is not None})
    PROJECTS.append((key, title, states, [full(s) for s in saves], rows, judged))


# ---------------------------------------------------------------- A: the save and a new index may differ
START = 'pub trait Start {\n    fn start() -> u8;\n}\n'
MIDDLE = 'use crate::start::Start;\n\npub trait Middle: Start {\n    fn pause() -> u8;\n}\n'
NO_START = 'pub trait Middle {\n    fn pause() -> u8;\n}\n'
CHAIN = {'lib.rs': 'pub mod start;\npub mod middle;\npub mod restart;\n', 'start.rs': START, 'restart.rs': 'use crate::middle::Middle;\n\npub trait Restart: Middle {\n    fn again() -> u8 {\n        Self::start()\n    }\n}\n'}
SELF = 'start.rs::Start.start'
project('A1', 'the trait in the middle comes last', {**CHAIN, 'middle.rs': LATER}, [{'middle.rs': MIDDLE}], [('restart.rs:5', 'start', ['-', SELF])], False)
project('A1b', 'the trait in the middle extends the first one only later', {**CHAIN, 'middle.rs': NO_START}, [{'middle.rs': MIDDLE}], [('restart.rs:5', 'start', ['none', SELF])], False)
project('A1c', 'the trait in the middle no longer extends the first one', {**CHAIN, 'middle.rs': MIDDLE}, [{'middle.rs': NO_START}], [('restart.rs:5', 'start', [SELF, 'none'])], False)
project('A1d', 'the trait in the middle is deleted', {**CHAIN, 'middle.rs': MIDDLE}, [{'middle.rs': None}], [('restart.rs:5', 'start', [SELF, '-'])], False)

MARKER = {'lib.rs': 'pub mod start;\npub mod marker;\npub mod call;\n', 'start.rs': 'pub trait Start {\n    fn start(&self) -> u8;\n}\n', 'call.rs': 'use crate::start::Start;\n\npub fn run<T: Start>(pool: &T) -> u8 {\n    Start::start(pool)\n}\n'}
project('A2', 'a second trait of the same name without the function comes and goes', {**MARKER, 'marker.rs': LATER}, [{'marker.rs': 'pub trait Start {}\n'}, {'marker.rs': GONE}], [('call.rs:4', 'start', SELF)], False)
project('A2b', 'the second trait was there from the start and goes', {**MARKER, 'marker.rs': 'pub trait Start {}\n'}, [{'marker.rs': GONE}], [('call.rs:4', 'start', SELF)], False)

CONFIG = 'pub struct Config;\nimpl Config {\n    pub fn load() -> Config { Config }\n}\n'
LOAD = 'use crate::server::Config;\n\npub fn run() {\n    Config::load();\n}\n'
TWO = {'lib.rs': 'pub mod server;\npub mod other;\npub mod call;\n', 'server.rs': CONFIG, 'other.rs': LATER, 'call.rs': LOAD}
project('A3', 'the calling file was saved before, then a second type of the same name comes', TWO, [{'call.rs': LOAD.replace(';\n}', ';\n    let _n = 1;\n}')}, {'other.rs': CONFIG}, {'other.rs': GONE}], [('call.rs:4', 'load', 'server.rs::Config.load')])
project('A5', 'a plain call through use super::*', {'lib.rs': 'pub mod child;\npub mod other;\n', 'other.rs': 'pub fn helper() -> u8 { 2 }\n', 'child.rs': 'use super::*;\n\npub fn run() {\n    helper();\n    super::helper();\n}\n'},
        [{'lib.rs': 'pub mod child;\npub mod other;\n\npub fn helper() -> u8 { 1 }\n'}], [('child.rs:4', 'helper', ['-', 'lib.rs::helper'], 'plain'), ('child.rs:5', 'helper', ['-', 'lib.rs::helper'])], False)

# ---------------------------------------------------------------- B: a new index is worse than what was there before the save
project('B1', 'a second type of the same name', TWO, [{'other.rs': CONFIG}, {'other.rs': GONE}], [('call.rs:4', 'load', 'server.rs::Config.load')])
TEXT = {'lib.rs': 'pub mod text;\npub mod other;\npub mod call;\n', 'text.rs': 'pub fn parse() -> u8 { 1 }\n', 'other.rs': LATER, 'call.rs': 'pub fn run() -> u8 {\n    crate::text::parse()\n}\n'}
project('B2', 'a helper of the same name in a test', TEXT, [{'other.rs': '#[cfg(test)]\nmod tests {\n    fn parse() {}\n}\n'}, {'other.rs': GONE}], [('call.rs:2', 'parse', 'text.rs::parse')])
project('B2b', 'a function of the same name inside another function', TEXT, [{'other.rs': 'pub fn outer() {\n    fn parse() {}\n    parse();\n}\n'}, {'other.rs': GONE}], [('call.rs:2', 'parse', 'text.rs::parse')])
OWN = 'pub struct Pool;\nimpl Pool {\n    pub fn start() -> u8 { 1 }\n}\n'
BOTH = {'lib.rs': 'pub mod start;\npub mod pool;\npub mod impls;\npub mod call;\n', 'start.rs': START, 'pool.rs': OWN, 'impls.rs': LATER, 'call.rs': 'use crate::pool::Pool;\n\npub fn run() -> u8 {\n    Pool::start()\n}\n'}
project('B3', 'a trait gives the type a second function of the same name', BOTH, [{'impls.rs': 'use crate::pool::Pool;\nuse crate::start::Start;\n\nimpl Start for Pool {\n    fn start() -> u8 { 2 }\n}\n'}, {'impls.rs': GONE}], [('call.rs:4', 'start', 'pool.rs::Pool.start')])
project('B3b', 'the same in the file of the type', BOTH, [{'pool.rs': OWN + '\nimpl crate::start::Start for Pool {\n    fn start() -> u8 { 2 }\n}\n'}], [('call.rs:4', 'start', 'pool.rs::Pool.start')])
STD = 'use std::thread;\n\npub fn run(a: &mut u8, b: &mut u8) {\n    thread::spawn(|| {});\n    std::mem::swap(a, b);\n    core::mem::swap(a, b);\n}\n'
project('B4', 'new functions named like some of the standard library', {'lib.rs': 'pub mod other;\npub mod call;\n', 'other.rs': LATER, 'call.rs': STD}, [{'other.rs': 'pub fn spawn() {}\npub fn swap() {}\n'}],
        [('call.rs:4', 'spawn', 'none'), ('call.rs:5', 'swap', 'none'), ('call.rs:6', 'swap', 'none')])
project('B4b', 'the same in a file named thread.rs', {'lib.rs': 'pub mod thread;\npub mod call;\n', 'thread.rs': LATER, 'call.rs': 'use std::thread;\n\npub fn run() {\n    thread::spawn(|| {});\n}\n'}, [{'thread.rs': 'pub fn spawn() {}\n'}], [('call.rs:4', 'spawn', 'none')], False)
project('B5', 'a function named like a macro', {'lib.rs': 'pub mod other;\npub mod call;\n', 'other.rs': LATER, 'call.rs': 'pub fn run() {\n    tracing::info!("x");\n}\n'}, [{'other.rs': 'pub fn info() {}\n'}], [('call.rs:2', 'info', 'none')])

# ---------------------------------------------------------------- C: no difference expected
MATCHER = 'pub struct Matcher;\nimpl Matcher {\n    pub fn build() -> Matcher { Matcher }\n}\n'
for key, pcre in ('C1', 'app/pcre'), ('C1b', 'app/pcre-core'):
    project(key, f'the same type in two crates, the second one in the folder {pcre[4:]}', {
        'app/Cargo.toml': workspace('regex', pcre[4:], 'cli'), 'app/regex/Cargo.toml': package('regex'), f'{pcre}/Cargo.toml': package('pcre'), 'app/cli/Cargo.toml': package('cli', ('regex', '../regex'), ('pcre', f'../{pcre[4:]}')),
        'app/regex/src/lib.rs': 'pub mod matcher;\npub use matcher::Matcher;\n\npub fn run() {\n    Matcher::build();\n}\n', 'app/regex/src/matcher.rs': MATCHER,
        'app/regex/tests/it.rs': 'use regex::Matcher;\n\n#[test]\nfn it() {\n    Matcher::build();\n}\n', f'{pcre}/src/lib.rs': 'pub mod matcher;\npub use matcher::Matcher;\n', f'{pcre}/src/matcher.rs': LATER,
        'app/cli/src/main.rs': 'use regex::Matcher;\n\nfn main() {\n    Matcher::build();\n    pcre::Matcher::build();\n}\n'},
        [{f'{pcre}/src/matcher.rs': MATCHER}, {f'{pcre}/src/matcher.rs': GONE}, {f'{pcre}/src/matcher.rs': MATCHER}],
        [*((place, 'build', 'app/regex/src/matcher.rs::Matcher.build') for place in ('app/regex/src/lib.rs:5', 'app/regex/tests/it.rs:5', 'app/cli/src/main.rs:4')),
         ('app/cli/src/main.rs:5', 'build', ['none', f'{pcre}/src/matcher.rs::Matcher.build'] * 2)], base='')
A_POOL = 'app/a/src/pool.rs::Pool.start'
project('C2', 'types handed on with pub use over two crates', {
    'app/Cargo.toml': workspace('a', 'b', 'c'), 'app/a/Cargo.toml': package('a'), 'app/c/Cargo.toml': package('c'), 'app/b/Cargo.toml': package('b', ('a', '../a'), ('c', '../c')),
    'app/a/src/lib.rs': 'pub mod pool;\n', 'app/a/src/pool.rs': OWN, 'app/c/src/lib.rs': OWN, 'app/b/src/lib.rs': 'pub use a::Pool as Queue;\npub mod call;\n',
    'app/b/src/call.rs': 'use a::Pool;\nuse crate::Queue;\n\npub fn run() {\n    Pool::start();\n    a::Pool::start();\n    Queue::start();\n}\n'},
    [{'app/a/src/lib.rs': 'pub mod pool;\npub use pool::Pool;\n'}, {'app/b/src/lib.rs': 'pub use c::Pool as Queue;\npub mod call;\n'}, {'app/c/src/lib.rs': GONE}],
    [('app/b/src/call.rs:5', 'start', ['-', A_POOL, A_POOL, A_POOL]), ('app/b/src/call.rs:6', 'start', ['-', A_POOL, A_POOL, A_POOL]), ('app/b/src/call.rs:7', 'start', ['-', A_POOL, 'app/c/src/lib.rs::Pool.start', '-'])], base='')
GENERIC = 'pub struct Pool<T>(pub Option<T>);\n\nimpl<T> Pool<T> {\n    pub fn start() -> Pool<T> { Pool(None) }\n}\n'
SPECIAL = 'pub struct Pool<T>(pub Option<T>);\n\nimpl Pool<u8> {\n    pub fn start() -> Pool<u8> { Pool(None) }\n}\n\nimpl Pool<u16> {\n    pub fn start() -> Pool<u16> { Pool(None) }\n}\n'
T, U8 = 'pool.rs::Pool.start', 'pool.rs::Pool<u8>.start'
project('C3', 'generic types', {'lib.rs': 'pub mod pool;\npub mod more;\npub mod call;\npub mod other;\n', 'pool.rs': LATER, 'other.rs': LATER,
    'more.rs': 'use crate::pool::Pool;\n\nimpl<T> Pool<T> {\n    pub fn same() -> Pool<T> {\n        Self::start()\n    }\n}\n\nimpl<U> Pool<U> {\n    pub fn renamed() -> Pool<U> {\n        Self::start()\n    }\n}\n',
    'call.rs': 'use crate::pool::Pool;\n\npub fn run() {\n    let _p: Pool<u8> = Pool::start();\n    Pool::<u8>::start();\n    <Pool<u8>>::start();\n}\n'},
    [{'pool.rs': GENERIC}, {'other.rs': 'pub fn start() {}\n'}, {'pool.rs': SPECIAL}],
    [('more.rs:5', 'start', ['none', T, T, '-']), ('more.rs:11', 'start', ['none', T, T, '-']), ('call.rs:4', 'start', ['none', T, T, '-']), ('call.rs:5', 'start', ['none', T, T, U8]), ('call.rs:6', 'start', ['none', T, T, U8])])
POOL = OWN + '\npub fn helper() -> u8 { 1 }\n'
START_P, HELPER = 'pool.rs::Pool.start', 'pool.rs::helper'
project('C4', 'calls in macros', {'lib.rs': 'pub mod pool;\npub mod call;\n', 'pool.rs': LATER,
    'call.rs': 'use crate::pool::Pool;\n\npub fn run() -> u8 {\n    assert_eq!(Pool::start(), 1);\n    println!("{}", crate::pool::helper());\n    let all = vec![Pool::start(), crate::pool::helper()];\n    all[0]\n}\n'}, [{'pool.rs': POOL}],
    [('call.rs:4', 'start', ['none', START_P]), ('call.rs:5', 'helper', ['none', HELPER]), ('call.rs:6', 'start', ['none', START_P]), ('call.rs:6', 'helper', ['none', HELPER])])
project('C5', 'a call outside every function', {'lib.rs': 'pub mod pool;\npub mod call;\n', 'pool.rs': LATER, 'call.rs': 'use crate::pool::Pool;\n\npub static SIZE: u8 = Pool::start();\n'}, [{'pool.rs': OWN.replace('pub fn', 'pub const fn')}], [('call.rs:3', 'start', ['none', START_P])])
TYPE = OWN.replace('Pool', 'Start')
NAMES = {'lib.rs': 'pub mod a;\npub mod b;\npub mod call;\n', 'a.rs': LATER, 'b.rs': LATER, 'call.rs': 'use crate::a::Start;\n\npub fn run() -> u8 {\n    Start::start()\n}\n'}
project('C6', 'a type and a trait of the same name, the type first', NAMES, [{'a.rs': TYPE}, {'b.rs': START}, {'a.rs': GONE}], [('call.rs:4', 'start', ['none', 'a.rs::Start.start', 'a.rs::Start.start', '-'])])
project('C6b', 'a type and a trait of the same name, the trait first', NAMES, [{'b.rs': START}, {'a.rs': TYPE}, {'b.rs': GONE}], [('call.rs:4', 'start', ['none', '-', 'a.rs::Start.start', 'a.rs::Start.start'])])
CRATES = {'app/Cargo.toml': workspace('a', 'b'), 'app/a/Cargo.toml': package('a'), 'app/b/Cargo.toml': package('b')}
project('C6c', 'a type and a trait of the same name in two crates', {**CRATES, 'app/a/src/lib.rs': 'pub mod start;\npub mod call;\n', 'app/a/src/start.rs': TYPE, 'app/a/src/call.rs': 'use crate::start::Start;\n\npub fn run() -> u8 {\n    Start::start()\n}\n', 'app/b/src/lib.rs': LATER},
        [{'app/b/src/lib.rs': START}, {'app/b/src/lib.rs': GONE}], [('app/a/src/call.rs:4', 'start', 'app/a/src/start.rs::Start.start')], base='')
WITH_SELF = 'pub trait Start {\n    fn start() -> u8;\n    fn both() -> u8 {\n        Self::start()\n    }\n}\n'
project('C7', 'Self::start() in a trait that exists in two crates', {**CRATES, 'app/a/src/lib.rs': 'pub mod start;\n', 'app/b/src/lib.rs': 'pub mod start;\n', 'app/a/src/start.rs': WITH_SELF, 'app/b/src/start.rs': LATER},
        [{'app/b/src/start.rs': WITH_SELF}, {'app/b/src/start.rs': GONE}], [('app/a/src/start.rs:4', 'start', 'app/a/src/start.rs::Start.start'), ('app/b/src/start.rs:4', 'start', ['-', 'app/b/src/start.rs::Start.start', '-'])], base='')
project('C8', 'a module with another file name', {'lib.rs': '#[path = "pool_v2.rs"]\npub mod pool;\npub mod legacy;\npub mod call;\n', 'pool_v2.rs': OWN, 'legacy/mod.rs': 'pub mod pool;\n', 'legacy/pool.rs': LATER, 'call.rs': 'pub fn run() -> u8 {\n    crate::pool::Pool::start()\n}\n'},
        [{'legacy/pool.rs': OWN}], [('call.rs:2', 'start', 'pool_v2.rs::Pool.start')])
PARSER = 'pub struct Parser;\nimpl Parser {\n    pub fn create() -> Parser { Parser }\n}\npub fn parse() -> u8 { 1 }\n'
USER = 'extern crate b;\npub mod other;\nuse b::Parser;\n\npub fn run() {\n    Parser::create();\n    b::parse();\n}\n'
REPOS = {'a/Cargo.toml': package('a', ('b', '../b')), 'a/src/lib.rs': USER, 'a/src/other.rs': LATER, 'b/Cargo.toml': package('b'), 'b/src/lib.rs': PARSER}
THERE = lambda *right: [('a/src/lib.rs:6', 'create', [r and r + '::Parser.create' if '/' in r else r for r in right]), ('a/src/lib.rs:7', 'parse', [r + '::parse' if '/' in r else r for r in right])]
B_LIB = 'b/src/lib.rs'
project('C9', 'two repositories, the first one gets the same names', REPOS, [{'a/src/other.rs': PARSER}, {'a/src/other.rs': GONE}], THERE(B_LIB, B_LIB, B_LIB), base='')
project('C9b', 'two repositories, the functions of the second one come last', {**REPOS, 'b/src/lib.rs': LATER}, [{'a/src/other.rs': PARSER}, {'b/src/lib.rs': PARSER}], THERE('none', 'none', B_LIB), base='')
project('C9c', 'two repositories, the manifest of the second one is saved first', REPOS, [{'b/Cargo.toml': package('b').replace('0.1.0', '0.1.1')}, {'a/src/other.rs': PARSER}], THERE(B_LIB, B_LIB, B_LIB), base='')
project('C9d', 'two repositories without extern crate', {**REPOS, 'a/src/lib.rs': USER.replace('extern crate b;', '// the crate b')}, [{'a/src/other.rs': PARSER}, {'a/src/other.rs': GONE}], THERE(B_LIB, B_LIB, B_LIB), base='')

# ---------------------------------------------------------------- D: only printed
project('D', 'a call on the result of a call', {'lib.rs': 'pub mod pool;\npub mod call;\n', 'pool.rs': LATER, 'call.rs': 'use crate::pool::Pool;\n\npub fn run() {\n    Pool::open().stop();\n}\n'},
        [{'pool.rs': 'pub struct Pool;\nimpl Pool {\n    pub fn open() -> Pool { Pool }\n    pub fn stop(&self) {}\n}\n'}], [('call.rs:4', 'open', ['none', 'pool.rs::Pool.open']), ('call.rs:4', 'stop', ['none', 'pool.rs::Pool.stop'], 'plain')], False)

# ---------------------------------------------------------------- G: the cases of #3050, here the repair should gain
CALLS = 'use crate::pool::{helper, Pool};\n\npub fn run() {\n    Pool::start();\n    crate::pool::Pool::start();\n    crate::pool::helper();\n    helper();\n}\n'
USERS = {'lib.rs': 'pub mod pool;\npub mod other;\npub mod more;\npub mod call;\n', 'pool.rs': POOL, 'other.rs': LATER, 'call.rs': CALLS, 'more.rs': 'use crate::pool::Pool;\n\nimpl Pool {\n    pub fn both() -> u8 {\n        Self::start()\n    }\n}\n'}


def users(*files):
    """the five calls, when the type and the function are in this file in each state"""
    at = lambda what: [f'{f}::{what}' if f.endswith('.rs') else f for f in files]
    return [('call.rs:4', 'start', at('Pool.start')), ('call.rs:5', 'start', at('Pool.start')), ('call.rs:6', 'helper', at('helper')), ('call.rs:7', 'helper', at('helper'), 'plain'), ('more.rs:5', 'start', at('Pool.start'))]


MOVED = 'pub use crate::other::{helper, Pool};\n'
A, O = 'pool.rs', 'other.rs'
project('G1', 'the calls are there before their functions', {**USERS, 'pool.rs': LATER}, [{'pool.rs': POOL}], users('none', A))
project('G1b', 'the calls are saved, then their functions', {**USERS, 'pool.rs': LATER, 'call.rs': LATER}, [{'call.rs': CALLS}, {'pool.rs': POOL}], users('-', 'none', A))
project('G2', 'the file is deleted and put back', USERS, [{'pool.rs': None}, {'pool.rs': POOL}], users(A, 'none', A))
project('G2b', 'the functions are taken out and put back', USERS, [{'pool.rs': 'pub struct Pool;\n'}, {'pool.rs': POOL}], users(A, 'none', A))
project('G3', 'the type moves, first out of the old file', USERS, [{'pool.rs': MOVED}, {'other.rs': POOL}], users(A, 'none', O))
project('G3b', 'the type moves, first into the new file', USERS, [{'other.rs': POOL}, {'pool.rs': MOVED}], users(A, A, O))
project('G3c', 'the type moves, both files at once', USERS, [{'pool.rs': MOVED, 'other.rs': POOL}], users(A, O))
project('G3d', 'the file gets another name', USERS, [{'pool.rs': None, 'pool/mod.rs': POOL}], users(A, 'pool/mod.rs'))
project('G4', 'the function of a trait comes later', {'lib.rs': 'pub mod start;\npub mod restart;\n', 'start.rs': 'pub trait Start {}\n', 'restart.rs': 'use crate::start::Start;\n\npub trait Restart: Start {\n    fn again() -> u8 {\n        Self::start()\n    }\n}\n'}, [{'start.rs': START}], [('restart.rs:5', 'start', ['none', SELF])])
project('G5', 'deleted and put back, and another type has functions of the same names', {**USERS, 'other.rs': POOL.replace('Pool', 'Queue')}, [{'pool.rs': None}, {'pool.rs': POOL}], users(A, 'none', A))
project('G6', 'another module gets a function of the same name first', {**TEXT, 'text.rs': LATER}, [{'other.rs': 'pub fn parse() -> u8 { 2 }\n'}, {'text.rs': 'pub fn parse() -> u8 { 1 }\n'}], [('call.rs:2', 'parse', ['none', 'none', 'text.rs::parse'])])


# ---------------------------------------------------------------- one daemon with its own home folder
class Daemon:
    def __init__(self, root, binary, port, files):
        root.mkdir(parents=True)
        self.root, self.binary, self.store = root, binary, root / 'store.sqlite'
        self.repos = sorted({f.split('/')[0] for f in files})
        home = root / 'home'
        for d in (home, root / 'tmp'):
            d.mkdir()
        self.env = {'PATH': '/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin', 'LANG': 'C.UTF-8', 'USER': 'user', 'SHELL': '/bin/bash', 'TMPDIR': str(root / 'tmp'), 'GORTEX_DAEMON_SOCKET': str(root / 'd.sock'), 'GORTEX_DAEMON_PIDFILE': str(root / 'd.pid'),
                    'GORTEX_DAEMON_LOGFILE': str(root / 'daemon.log'), 'GORTEX_POTION_DOWNLOAD': '0', **{k: str(home) for k in ('HOME', 'XDG_CONFIG_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR')}}
        for f, t in files.items():
            (root / f).parent.mkdir(parents=True, exist_ok=True)
            (root / f).write_text(t)
        for r in self.repos:
            for a in (('init', '-q', '-b', 'main', '.'), ('add', '-A', '.'), ('commit', '-q', '-m', 'start')):
                subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'gc.auto=0', *a], cwd=root / r, env=self.env, check=True, stdout=subprocess.DEVNULL)
        self.log = open(root / 'stdout.txt', 'w')
        self.p = subprocess.Popen([binary, 'daemon', 'start', '--backend-path', str(self.store), '--http-addr', f'127.0.0.1:{port}'], cwd=root, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=subprocess.STDOUT)
        self.wait(lambda: urllib.request.urlopen(f'http://127.0.0.1:{port}/v1/health', timeout=5).status == 200, 'the daemon did not answer')
        for r in self.repos:
            self.wait(lambda: subprocess.run([binary, 'track', '--loading-wait', '5m', str(root / r)], cwd=root / r, env=self.env, stdin=subprocess.DEVNULL, stdout=self.log, stderr=self.log).returncode == 0, f'{r} is not tracked')
        self.settle()

    def wait(self, ready, failed, limit=300):
        end = time.time() + limit
        while time.time() < end and self.p.poll() is None:
            try:
                if ready():
                    return
            except OSError:
                pass
            time.sleep(1)
        raise RuntimeError(failed + ': ' + (self.root / 'stdout.txt').read_text(errors='replace')[-500:])

    def used(self):
        """processor seconds of the daemon and of what it has started"""
        found = {}
        if os.path.isdir('/proc/self'):
            for d in os.listdir('/proc'):
                if d.isdigit():
                    try:
                        s = open(f'/proc/{d}/stat').read().rsplit(')', 1)[1].split()
                    except OSError:
                        continue
                    found[int(d)] = int(s[1]), sum(map(int, s[11:15])) / os.sysconf('SC_CLK_TCK')
        else:
            for line in subprocess.run(['ps', '-axo', 'pid=,ppid=,time='], capture_output=True, text=True).stdout.splitlines():
                pid, parent, t = line.split()
                found[int(pid)] = int(parent), sum(float(x) * 60 ** n for n, x in enumerate(reversed(re.split('[:-]', t))))
        total, todo = 0, [self.p.pid]
        while todo:
            p = todo.pop()
            total += found.get(p, (0, 0))[1]
            todo += [c for c, (parent, _) in found.items() if parent == p]
        return total

    def pending(self):
        r = subprocess.run([self.binary, 'daemon', 'status', '--format', 'json'], cwd=self.root / self.repos[0], env=self.env, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=120)
        try:
            s = json.loads(r.stdout)
        except ValueError:
            return ['no answer']
        found = [k for k in ('ready', 'enrichment_complete') if not s.get(k)]

        def walk(o):
            for k, v in o.items() if isinstance(o, dict) else enumerate(o) if isinstance(o, list) else ():
                if v and k in ('relations_pending', 'loading', 'rebuild_phase', 'restamp_state', 'work_outstanding'):
                    found.append(f'{k}={json.dumps(v)[:80]}')
                walk(v)
        walk(s)
        return found

    def settle(self, limit=240):
        """until the daemon was quiet for a while and names no open work"""
        time.sleep(3)
        start = quiet = time.time()
        used, why = self.used(), ['never quiet']
        while time.time() - start < limit:
            time.sleep(1)
            now = self.used()
            if now - used > .2:
                quiet = time.time()
            used = now
            if self.p.poll() is not None:
                raise RuntimeError('the daemon stopped')
            if time.time() - quiet >= QUIET:
                why = self.pending()
                if not why:
                    return
                time.sleep(2)
                used = self.used()
        raise RuntimeError(f'not at rest after {limit} s: {why}')

    def save(self, files):
        for f, t in files.items():
            target = self.root / f
            if t is None:
                target.unlink()
                continue
            target.parent.mkdir(parents=True, exist_ok=True)
            (self.root / 'tmp/next').write_text(t)
            os.replace(self.root / 'tmp/next', target)
        self.settle()

    def calls(self):
        """{(file:line, name): (target, origin)} of all calls"""
        d = sqlite3.connect(f'{self.store.resolve().as_uri()}?mode=ro', uri=True, timeout=30)
        text = 'from_key' in {c[1] for c in d.execute('PRAGMA table_info(edges)')}
        q = ('SELECT (SELECT text FROM edge_paths WHERE key = file_key), line, (SELECT text FROM symbol_ids WHERE key = to_key), origin' if text else 'SELECT file_path, line, to_id, origin') + " FROM edges WHERE view_gen = 0 AND kind = 'calls'"
        found = collections.defaultdict(set)
        for f, line, to, origin in d.execute(q):
            found[f'{f}:{line}', re.split(r'::|\.', to)[-1].split('#')[0]].add((to, origin or 'no origin'))
        d.close()
        return {k: min(v, key=lambda x: ('unresolved' in x[0], x)) for k, v in found.items()}

    def stop(self):
        subprocess.run([self.binary, 'daemon', 'stop'], cwd=self.root, env=self.env, stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
        try:
            self.p.wait(60)
        except subprocess.TimeoutExpired:
            self.p.kill()
        self.log.close()
        shutil.rmtree(self.root, ignore_errors=True)


def mark(found, right, files):
    """what a row is: right, wrong, open, or not judged"""
    to = found[0] if found else ''
    if to.split('::')[0] not in files:   # open, or something outside the project
        return 'open'
    if right == '-':
        return 'linked'
    plain = lambda x: re.sub(r'<.*?>+', '', x)
    return 'right' if to == right or '<' not in right and plain(to) == right else 'wrong'


def compiles(root, files):
    cargo = shutil.which('cargo')
    if not cargo:
        return 'not checked'
    for f, t in files.items():
        (root / f).parent.mkdir(parents=True, exist_ok=True)
        (root / f).write_text(t)
    top = root / ('app' if (root / 'app').exists() else 'a')
    r = subprocess.run([cargo, 'check', '--offline', '--quiet', '--all-targets', '--message-format', 'short'], cwd=top, env={**os.environ, 'RUSTFLAGS': '-Awarnings', 'CARGO_TARGET_DIR': str(root / 'target')}, capture_output=True, text=True)
    out = 'yes' if not r.returncode else 'no: ' + next((x for x in r.stderr.splitlines() if 'error' in x), r.stderr[:120])[:150]
    shutil.rmtree(root, ignore_errors=True)
    return out


def main(root, versions, part, parts, only):
    port, bad = iter(range(7710, 60000, 3)), []
    mine = [p for i, p in enumerate(PROJECTS) if (p[0] in only if only else i % parts == part - 1)]
    say(f'{len(PROJECTS)} projects, {len(mine)} in this part, versions: {", ".join(versions)}')

    def follow(p, v, n):
        d = Daemon(root / f'{p[0]}-{v[:4]}-{n}', versions[v], next(port), p[2][0])
        out = [d.calls()]
        for s in p[3]:
            d.save(s)
            out.append(d.calls())
        d.stop()
        return out

    def fresh(p, v, i):
        d = Daemon(root / f'{p[0]}-{v[:4]}-n{i}', versions[v], next(port), p[2][i])
        out = d.calls()
        d.stop()
        return out

    def safe(f, *a):
        for again in (True, False):
            try:
                return f(*a)
            except Exception:
                say(f'{"again" if again else "RESULT BAD"} {a[0][0]} {a[1:]}: ' + traceback.format_exc()[-700:])
        bad.append(a[0][0])
        return None

    with concurrent.futures.ThreadPoolExecutor(int(os.environ.get('SIDE', '5'))) as pool:
        saves = {(p[0], v, n): pool.submit(safe, follow, p, v, n) for n in range(ROUNDS) for p in mine for v in versions}
        news = {(p[0], v, i): pool.submit(safe, fresh, p, v, i) for p in mine for v in versions for i in range(1, len(p[2])) if p[2][i] != p[2][0]}
        valid = {(p[0], i): pool.submit(compiles, root / f'{p[0]}-c{i}', files) for p in mine for i, files in enumerate(p[2])}
        valid = {k: f.result() for k, f in valid.items()}
        saves, news = {k: f.result() for k, f in saves.items()}, {k: f.result() for k, f in news.items()}
    names = list(versions)
    lost, wrong, moved, gained, missing = (collections.defaultdict(list) for _ in range(5))
    for key, title, states, steps, calls, judged in mine:
        if key in bad:
            continue
        say(f'\n== {key}: {title}' + ('' if judged else ' (only printed)'))
        for i in range(len(states)):
            files = {f for f in states[i]}
            say(f'-- {key}, ' + ('at the start' if not i else f'save {i}: ' + ', '.join(f + ('' if t is not None else ' deleted') for f, t in steps[i - 1].items())) + f' | valid Rust: {valid[key, i]}')
            for place, name, right, kind in calls:
                seen = {}
                for v in names:
                    rounds = [saves[key, v, n][i].get((place, name)) for n in range(ROUNDS)]
                    marks = C(mark(r, right[i], files) for r in rounds)
                    first = news.get((key, v, i)) if i else None
                    first = first if first is not None else saves[key, v, 0][0]
                    new = first.get((place, name))
                    seen[v] = marks, mark(new, right[i], files), C(rounds)
                    targets = ' or '.join(f'{r[0]} [{r[1]}]' if r else 'no row' for r in seen[v][2])
                    say(f'ROW {key} | {i} | {place} {name} | right: {right[i]} | {v:9} | {"at the start" if not i else "after the save"}: ' + ', '.join(f'{m} {n}' for m, n in sorted(marks.items())) + f' {targets}'
                        + (f' | new index: {seen[v][1]} {new[0] + " [" + new[1] + "]" if new else "no row"}' if i else ''))
                if not i or right[i] == '-':
                    continue
                for old, new in ((a, names[-1]) for a in names[:-1]):
                    (a, _, ta), (b, there, tb) = seen[old], seen[new]
                    what = f'{key} save {i} {place} {name}' + ('' if judged else ' (only printed)')
                    side = lambda t: t[old, judged]
                    b['right'] < a['right'] and side(lost).append(what)
                    b['right'] > a['right'] and side(gained).append(what)
                    b['wrong'] > a['wrong'] and side(wrong).append(what)
                    a['wrong'] and b['wrong'] and ta != tb and side(moved).append(what)
                if key[0] == 'G' and i == len(states) - 1 and kind == 'path' and seen[names[-1]][1] == 'right' and seen[names[-1]][0]['right'] < ROUNDS:
                    missing[names[-1], True].append(f'{key} {place} {name}')
    say('')
    new, decides, before = names[-1], 'c24e58779', '42702e1c5'
    for old in names[:-1]:
        for judged in (True, False):
            for what, table in (('right links lost', lost), ('wrong links more', wrong), ('wrong, but another function', moved), ('right links gained', gained)):
                rows = table[old, judged]
                say(f'SUM {new} compared with {old}, {"judged projects" if judged else "projects that are only printed"}, {what}: {len(rows)} {rows}')
    say(f'SUM {new}, calls of #3050 that a new index links and the save does not: {len(missing[new, True])} {missing[new, True]}')
    trial = len(names) < 4
    counts = lambda rows: [x for x in rows if x.split()[0] not in ('C3', 'B3b', 'C6b', 'C9d', 'G3d')]
    parts_ = {'lost against c24e58779': counts(lost[decides, True]), 'wrong more than c24e58779': counts(wrong[decides, True]), 'lost against 42702e1c5': counts(lost[before, True])}
    steps = sum(map(len, parts_.values()))
    for what, rows in parts_.items():
        say(f'SUM without the accepted projects, {what}: {len(rows)} {rows}')
    if bad:
        say(f'RESULT BAD not measured: {sorted(set(bad))}')
    elif trial:
        say(f'RESULT trial of the script, nothing is decided: {new} compared with {decides}: {steps} rows would be a step back, {len(missing[new, True])} calls of #3050 stay open')
    else:
        say(f'RESULT {"BAD" if steps else "ok"} steps back: {steps}; RESULT {"BAD" if missing[new, True] else "ok"} calls of #3050 that stay open: {len(missing[new, True])}')
    sys.exit(bool(bad) or not trial and bool(steps or missing[new, True]))


if __name__ == '__main__':
    root = P(sys.argv[1])
    shutil.rmtree(root, ignore_errors=True)
    root.mkdir(parents=True)
    main(root, dict(v.split('=', 1) for v in sys.argv[2].split(',')), int(os.environ.get('PART', '1')), int(os.environ.get('PARTS', '3')), set(filter(None, os.environ.get('ONLY', '').split(','))))
PY
for f in gortex_linux_amd64.tar.gz checksums.txt; do curl -fsSL --retry 5 --retry-all-errors -o "$work/dl/$f" "https://github.com/zzet/gortex/releases/download/v0.64.14/$f" || { echo "RESULT BAD no download"; exit 1; }; done
(cd "$work/dl" && grep -E ' \*?gortex_linux_amd64.tar.gz$' checksums.txt | sha256sum -c -) || { echo "RESULT BAD wrong checksum"; exit 1; }
mkdir -p "$work/old" && tar -xzf "$work/dl/gortex_linux_amd64.tar.gz" -C "$work/old" && cp "$(find "$work/old" -type f -name gortex | head -1)" "$work/gortex-v0.64.14" || { echo "RESULT BAD no program"; exit 1; }
versions="v0.64.14=$work/gortex-v0.64.14"
for c in "$base" "$before" "$new"; do
  n=${c:0:9}; [ -e "$work/gortex-$n" ] && continue
  git worktree add -q --detach "$work/src-$n" "$c" && (cd "$work/src-$n" && go build -trimpath -o "$work/gortex-$n" ./cmd/gortex) || { echo "RESULT BAD build of $c"; exit 1; }
  versions="$versions,$n=$work/gortex-$n"
done
echo "language servers that the daemon can see: $(PATH=/usr/local/bin:/usr/bin:/bin; for s in rust-analyzer gopls clangd; do command -v $s; done | tr '\n' ' ')"
echo "cargo: $(cargo --version 2>&1 | head -1)"
python3 -I -u "$work/projects.py" "$work/r" "$versions" 2>&1
