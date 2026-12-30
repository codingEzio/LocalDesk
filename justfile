default:
    @just --list

# Z-Platform manages launchd and the per-project staging directory.
zp_root := env("ZP_ROOT", "../Z-Platform")

dev:
    zp start localdesk-api
    zp start localdesk-web

web-test:
    GOTOOLCHAIN=local GOPROXY=off go -C webproxy test ./...

web-build:
    mkdir -p Local/bin
    CGO_ENABLED=0 GOTOOLCHAIN=local GOPROXY=off go -C webproxy build -trimpath -buildvcs=false -ldflags="-s -w" -o ../Local/bin/localdesk-web .

test: web-test
    python3 -B "{{zp_root}}/recipe.py" test backend/atomic_json.ts

lint:
    GOTOOLCHAIN=local GOPROXY=off go -C webproxy vet ./...
    deno task check

build: web-build
    deno task build
    python3 -B "{{zp_root}}/recipe.py" stage

install:
    test -x Local/bin/localdesk-web
    test -s frontend/dist/index.html
    python3 -B "{{zp_root}}/recipe.py" install

clean:
    python3 -B "{{zp_root}}/recipe.py" clean

# The test recipe runs this target in a disposable checkout.
_zp-test:
    test -n "$ZP_TEST_HOME" && test "$HOME" = "$ZP_TEST_HOME"
    deno eval --no-config 'import { atomicJson } from "./backend/atomic_json.ts"; const p="fixture.json"; await atomicJson(p,{n:1}); await atomicJson(p,{n:2}); if(JSON.parse(await Deno.readTextFile(p)).n!==2)throw Error("replace failed")'
