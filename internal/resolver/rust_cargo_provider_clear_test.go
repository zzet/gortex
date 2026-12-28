package resolver

import (
	"reflect"
	"sync"
	"testing"
)

// Every answer kept for one pass is wrong for the next one, when files have
// changed in between.
func TestRustCargoProvidersForgetEverythingBetweenPasses(t *testing.T) {
	var c rustCargoProviders
	fields := reflect.ValueOf(&c).Elem()
	caches := make([]*sync.Map, fields.NumField())
	for i := range caches {
		caches[i] = (*sync.Map)(fields.Field(i).Addr().UnsafePointer())
		caches[i].Store("key", "answer")
	}
	c.clear()
	for i, cache := range caches {
		if _, kept := cache.Load("key"); kept {
			t.Errorf("clear keeps %s", fields.Type().Field(i).Name)
		}
	}
}
