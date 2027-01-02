package mcp

import (
	"crypto/sha256"
	"encoding/hex"
)

func atomicFileMove(source, destination, expectedSHA256 string) batchEditItem {
	return batchEditItem{
		Op:              "move_file",
		SourcePath:      source,
		DestinationPath: destination,
		ExpectedSHA256:  expectedSHA256,
	}
}

func atomicFileDelete(path, expectedSHA256 string) batchEditItem {
	return batchEditItem{Op: "delete_file", Path: path, ExpectedSHA256: expectedSHA256}
}

func atomicFileCreate(path, content string) batchEditItem {
	return batchEditItem{Op: "create_file", Path: path, Content: &content}
}

func testSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}
