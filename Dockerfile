# The server: one static binary in an image with no shell and no package manager.

FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/seatswift ./cmd/seatswift

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/seatswift /seatswift
EXPOSE 3000
# SIGTERM reaches the process directly, since there is no shell in between.
ENTRYPOINT ["/seatswift"]
CMD ["api"]
