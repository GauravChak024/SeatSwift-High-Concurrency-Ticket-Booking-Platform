# 3. Catalogue and seat maps

## The seat map cache

The seat map is the most requested endpoint during a sale. It is 30 KB of JSON built from a 300-row join, and showing a sold seat as free sends a customer into an error.

### Why not just delete the key when something changes?

Because of this order of events:

1. A reader misses the cache and queries Postgres. It now holds the old map.
2. A booking commits and deletes the cache key.
3. The reader writes its old map into the cache.

Everyone now sees a free seat that isn't, until the TTL runs out.

### Versioned keys

Each show has a version token. Changing a seat replaces the token. A map is stored under the token that was read *before* querying Postgres, so in step 3 the reader writes to a key nobody will look up again.

The token is a random string. My Node.js version used a counter, which has a hole: if Redis loses its data the counter starts again from zero, and an old map still cached under version 1 becomes current again.

### Three places to find a map

| Layer | Cost | Why it is safe |
|---|---|---|
| Process memory | One small Redis `GET` for the version | Content under a version never changes |
| Redis | 30 KB over the network | Same |
| Postgres | One query, shared by everyone waiting | Source of truth |

The version always comes from Redis. An instance never decides by itself that its copy is current.

### Merging concurrent misses

When a popular show changes, hundreds of readers miss at once. `singleflight` lets one query serve all of them. Two details matter:

- **The version is part of the flight key.** Otherwise a request arriving after a change could join a query that started before it.
- **The query is detached from its first caller.** `singleflight` runs the function with whatever context the first caller had. If that browser disconnects, everyone else would get its cancellation error.

## The line-up

Movies are retired, never deleted. Shows, bookings and payments point at them, and an early version of this project lost customer bookings in a cascade from exactly that delete.

A TMDb sync fetches and checks everything first, then swaps the line-up in one transaction. If TMDb is down or returns too few usable movies, the current line-up stays on sale. Unbooked future shows of retired movies are removed, and booked ones stay.

That removal races with customers. It locks the show rows, which waits for reservations in progress, then checks again for bookings before deleting. A reservation takes a share lock on its show, so a new one can't slip in between.

## Time

Everything is `TIMESTAMPTZ`. The schedule is computed in Postgres with `AT TIME ZONE 'Asia/Kolkata'`, so an 08:00 show is at 08:00 in the cinema whatever zone the servers use. In Go, IST is a fixed +05:30 zone: India has no daylight saving, and the container then needs no timezone database.
