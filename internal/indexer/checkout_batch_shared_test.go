package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

func checkoutBatchHash(t *testing.T, path string) string {
	t.Helper()
	bytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes)
	return hex.EncodeToString(sum[:])
}
