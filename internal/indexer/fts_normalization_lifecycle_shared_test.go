package indexer

import "errors"

var errFTSLifecycleWrite = errors.New("injected FTS replacement failure")
var errFTSLifecycleReset = errors.New("injected FTS reset failure")
var errFTSLifecycleBatch = errors.New("injected FTS batch failure")
var errFTSLifecycleFinalize = errors.New("injected FTS finalization failure")
