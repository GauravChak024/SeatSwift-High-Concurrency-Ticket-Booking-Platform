# 7. Live seat maps

When someone takes a seat, everyone else looking at that show should see it go.

```mermaid
flowchart LR
    E[Booking commits<br/>on instance A] -->|PUBLISH| R[(Redis)]
    R --> HA[Hub on A]
    R --> HB[Hub on B]
    HA --> C1[Browser]
    HA --> C2[Browser]
    HB --> C3[Browser]
```

## Why Server-Sent Events?

Updates only go one way, from server to browser. SSE is plain HTTP, so it passes through nginx and existing middleware, and the browser reconnects by itself. WebSockets would add a second protocol, a library and hand-written reconnects, to gain an upstream channel nothing needs. Polling every second from thousands of browsers costs far more than it tells them.

## The hub

Each open stream has one goroutine and one buffered channel. Broadcasting puts the same byte slice on every channel, so a message is encoded once however many browsers want it. Delivering to 10,000 clients takes 2.3 ms and three allocations on my laptop.

The map of clients sits behind an `RWMutex`. Broadcasts take the read side and run in parallel, and only joining and leaving take the write side. The alternative, one goroutine that owns the map and takes commands over a channel, would put every show's traffic through a single queue.

## Slow clients

A phone on a bad connection stops reading, and its channel fills up. There are three choices:

| Choice | Result |
|---|---|
| Wait for it | One phone stops updates for everyone |
| Skip the message | It shows a sold seat as free and never finds out |
| Disconnect it | It reconnects by itself and fetches the current map |

So the hub uses a non-blocking send, and a full buffer ends the stream. Nothing is lost that the reconnect doesn't repair. My Node.js version wrote to every response without looking at whether it was being read, so memory grew for as long as a stuck client stayed connected.

## Missed messages

Redis Pub/Sub keeps nothing for a subscriber that was away. When the subscription comes back, the hub can't know what it missed, so it tells every browser to check its map. That check is a conditional request, and most of them get a 304.

If Redis is down when a booking commits, the instance still tells its own browsers directly.

Events carry the seat's new status and not a change to apply, so receiving one twice does no harm.

## Order matters after a commit

Holds are updated first, then the cached map is invalidated, and only then are browsers told. A browser may fetch the map the instant it hears, and must not be given the old one.

## Shutting down

An HTTP server waits for open requests before it stops, and a stream never ends by itself. So the hub closes every stream as soon as shutdown begins.

All those browsers then reconnect. If they did it at once, the remaining instances would take the whole crowd in the same second, so each stream starts by giving its browser a random retry delay between one and five seconds.
