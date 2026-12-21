# syntax=docker/dockerfile:1
# The server: one static binary in an image with no shell and no package manager.

FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
# Only to read which commit this is. It stays in this stage. The odd pattern lets
# a copy of the source without .git build too, and report no commit.
COPY go.mod .gi[t] /git/
RUN <<'SH'
set -eu
g() {
    git --git-dir=/git --work-tree=/src --no-optional-locks \
        -c safe.directory='*' -c core.fileMode=false "$@"
}
pkg=seatswift/internal/buildinfo
stamp="-X $pkg.builtAt=$(date -u +%Y-%m-%dT%H:%M:%SZ)"
if commit=$(g rev-parse HEAD 2>/dev/null); then
    stamp="$stamp -X $pkg.commit=$commit -X $pkg.committedAt=$(g log -1 --format=%cI)"
    stamp="$stamp -X $pkg.version=$(g describe --tags --exact-match 2>/dev/null || true)"
    # Tests aren't in the build context, so leave them out of the comparison.
    if [ -n "$(g status --porcelain -- cmd internal migrations go.mod go.sum ':!*_test.go')" ]; then
        stamp="$stamp -X $pkg.modified=true"
    fi
fi
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w $stamp" -o /out/seatswift ./cmd/seatswift
SH

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/seatswift /seatswift
EXPOSE 3000
# SIGTERM reaches the process directly, since there is no shell in between.
ENTRYPOINT ["/seatswift"]
CMD ["api"]
