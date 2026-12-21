# SeatSwift API in Postman

55 requests with bodies, descriptions and tests. Each one saves what the next needs, so there are no IDs to copy.

It is the collection my Node.js version uses, with two addresses changed, two requests added for the support page, and three dropped. The time of the last movie sync comes with the movie list, and the public status endpoint replaced the admin overview and job summary. Passing it is how I know the Go server keeps the same contract.

## In Postman

1. **Import** both JSON files in this folder.
2. Choose the **SeatSwift Local** environment.
3. Run **0. Start here**, then folders 3 to 8 for a whole booking, then folder 1 to see the jobs it created.

| Variable | Points at |
|---|---|
| `baseUrl` | nginx, `http://localhost:8080`. Use `http://localhost:3000` if you run the API by itself |
| `instanceUrl` | One API instance, for health checks and metrics. nginx doesn't expose those |

**Simulate a payment** sends a correctly signed webhook, so a booking can be finished with no Stripe account. `stripeWebhookSecret` has to match the server's `STRIPE_WEBHOOK_SECRET`.

Signup and reset codes appear in the server log when `MAIL_TRANSPORT=log`. Put the code in the `otp` variable.

## From the command line

With the Docker stack running in development mode and seeded with `--profile demo`, this runs everything except the live stream, which never ends:

```bash
docker run --rm --network seatswift_default -v "$PWD/postman:/p:ro" node:24-slim \
  npx --yes newman@6 run /p/SeatSwift.postman_collection.json \
  -e /p/SeatSwift.local.postman_environment.json \
  --env-var baseUrl=http://web:8080 --env-var instanceUrl=http://api-1:3000 \
  --folder "0. Start here - sign in" --folder "2. Health and metrics" --folder "3. Catalogue" \
  --folder "4. Seat map" --folder "5. Booking flow" --folder "6. Payment" \
  --folder "7. Gate check-in (operator)" --folder "8. Cancelling" \
  --folder "1. Monitoring - jobs and workers (admin)" --folder "9. Errors and access control" \
  --folder "10. Account"
```

## Changing it

Edit `build-collection.mjs` and run `node postman/build-collection.mjs`. The JSON files are generated.
