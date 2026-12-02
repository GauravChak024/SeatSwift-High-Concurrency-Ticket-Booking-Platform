# 5. Payments

Two facts shape this whole part. A browser can lie or disappear, and Stripe may tell us something late, twice, or out of order.

## One function settles every payment

```mermaid
flowchart LR
    B[Browser: verify] -->|asks Stripe| S[Settle]
    W[Signed webhook] --> S
    S -->|held, right amount| C[Confirmed<br/>payment recorded<br/>emails queued]
    S -->|seen before| D[Same answer again]
    S -->|anything else| R[Payment recorded<br/>refund queued]
```

The browser's report of success is only a hint. `verify` asks Stripe directly, and the webhook is checked against Stripe's signature. Both call `Engine.Settle`, which is idempotent, so their order doesn't matter.

### Why have both?

The customer may close the tab before `verify` runs, so the webhook is the one that has to work. But it can be delayed, and people don't like waiting on a spinner. `verify` gives them an answer straight away.

## Exactly once

`Settle` locks the reservation row first. Parallel deliveries queue on that lock, and the second one then sees the payment the first one recorded. A unique index on the payment ID backs that up.

This relies on `READ COMMITTED`: each statement sees what has committed by the time it starts. Under `REPEATABLE READ` the second transaction would keep its old snapshot and miss the first one's payment.

## Money is never kept for nothing

If the hold has gone, the amount or currency is wrong, or the booking is already paid, the payment is recorded and a refund job is queued *in the same transaction*. No crash can leave a payment recorded with nobody assigned to return it.

A payment that lands just after the deadline still counts if the seats are still attached. The customer paid and nobody else has the seats, so refusing would help no one.

## Closing doors

An open payment intent can still be paid. When a hold is cancelled or lapses, a job cancels its intent.

There is a gap in the obvious version of this. A customer can cancel while the server is still waiting for Stripe to create the intent. The cancel sees no intent to close, and then the new one is saved to a dead reservation. So saving it is conditional on the reservation still being pending, and if it isn't, the intent is queued for cancellation.

## Webhooks

- The signature covers the raw bytes, so the body is read before any JSON parsing.
- With no secret configured the endpoint refuses everything. Failing open would let anyone confirm a booking for free.
- The event ID is recorded *after* handling. If the process dies halfway, Stripe's retry runs it again. Settling twice is harmless, and losing a payment isn't.
- The endpoint sits outside the rate limiter, because Stripe's retries are not abuse.

## Testing without Stripe

The tests run the real Stripe SDK against a small HTTP server that imitates the API. A mocked interface would never notice a wrongly encoded request or a misread error code.
