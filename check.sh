#!/bin/bash
set -euo pipefail
export CGO_ENABLED=1 CGO_CFLAGS="-O2 -g -fno-strict-aliasing" CGO_CXXFLAGS="-O2 -g -fno-strict-aliasing"
stem="$RUNNER_TEMP/route-receiver-evidence"
mkdir -p "$stem/fixture"
base=5229fe292a31c25e694decf83f4da476fd2c3b33
pin=a57c9f777e68059f5d1985b7ccb519c57bc726fe
git fetch -q origin +refs/pull/3676/head:refs/remotes/pr/3676
test "$(git rev-parse refs/remotes/pr/3676)" = "$pin"
for arm in base trial; do git worktree add -q --detach "$stem/$arm" "$base"; done
git -C "$stem/trial" -c user.name=Validation -c user.email=validation@example.invalid -c commit.gpgsign=false merge -q --no-ff --no-edit "$pin"
test "$(git -C "$stem/trial" rev-parse HEAD^{tree})" = 71f48d23b79a30637fda97aba4f29ec1fd6988fb
printf %s 'module example.test/routeproof

go 1.27.3
' >"$stem/fixture/go.mod"
printf %s 'package fixture

import "net/http"

type Service struct {
 route *http.ServeMux
}
' >"$stem/fixture/other.go"
printf %s 'package fixture

import (
 "net/http"
 "sync"
)

type separateCache struct {
 route sync.Map
}

var records, mux = &sync.Map{}, http.NewServeMux()

func register(s *Service) {
 s.route.HandleFunc("GET /real-service", respond)
 mux.HandleFunc("GET /real-mux", respond)
 records.Delete("/storage-only")
}

func respond(w http.ResponseWriter, _ *http.Request) {
 w.WriteHeader(http.StatusNoContent)
}
' >"$stem/fixture/routes.go"
printf %s 'package contracts

import (
 "os"
 "sort"
 "strings"
 "testing"
)

func TestCompiledStandardRouteReceivers(t *testing.T) {
 src,err:=os.ReadFile(os.Getenv("ROUTE_RECEIVER_SOURCE"))
 if err!=nil { t.Fatal(err) }
 var ids []string
 for _,c:=range (&HTTPExtractor{}).Extract("routes.go",src,nil,nil) {
  ids=append(ids,c.ID)
 }
 sort.Strings(ids)
 t.Logf("RECEIVERS %s %s",os.Getenv("ROUTE_ARM"),strings.Join(ids," "))
}
' >"$stem/route_test.go"
gofmt -w "$stem/route_test.go" "$stem/fixture/routes.go" "$stem/fixture/other.go"
(cd "$stem/fixture" && go test ./...)
export ROUTE_RECEIVER_SOURCE="$stem/fixture/routes.go"
race=(-race -trimpath -gcflags=modernc.org/sqlite/lib=-race=false -gcflags=modernc.org/libc/...=-race=false)
for arm in base trial; do
  jq -n --arg src "$stem/$arm/internal/contracts/route_3676_diagnostic_test.go" --arg dst "$stem/route_test.go" "{Replace:{(\$src):\$dst}}" >"$stem/$arm.json"
  (cd "$stem/$arm" && ROUTE_ARM="$arm" go test "${race[@]}" -overlay "$stem/$arm.json" ./internal/contracts -run "^TestCompiledStandardRouteReceivers$" -count=1 -v)
done
