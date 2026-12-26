# DuckDB on Cloud Run

This private HTTP service counts distinct event IDs. It uses Drops and a
single DuckDB file in Google Cloud Storage. The first POST creates the
database. A GET before the first write returns zero.

## Local build and test

Run from the repository root with Docker and a Linux amd64 builder.

```sh
docker build --load --platform linux/amd64 -f examples/duckdb-cloud-run/Dockerfile -t drops-events .
```

The build runs the HTTP test with real DuckDB and an in-process GCS JSON API
fixture. It checks creation, duplicate IDs, cache hits, disk promotion and
invalidation. No credentials are needed. The service uses Application
Default Credentials at runtime. It reads BUCKET (name only), optional
DB_KEY (default db/events.duckdb) and PORT (default 8080).

## Deploy a private service

Use a billing-enabled project, a recent gcloud CLI and a Docker builder.
The deployer needs permissions to enable APIs, create resources, push an
image, deploy Cloud Run and act as the runtime service account. These
commands create resources. Run them once in a new project from the repo
root. Replace the project ID and bucket name with your own unique values.

```sh
PROJECT="your-project-id"
REGION="europe-west8"
BUCKET="your-globally-unique-bucket"
SERVICE="drops-events"
SA="drops-events@$PROJECT.iam.gserviceaccount.com"
IMAGE="$REGION-docker.pkg.dev/$PROJECT/drops/events:v1"

gcloud config set project "$PROJECT"
gcloud services enable run.googleapis.com artifactregistry.googleapis.com storage.googleapis.com iam.googleapis.com
gcloud storage buckets create "gs://$BUCKET" --location="$REGION" --uniform-bucket-level-access
gcloud iam service-accounts create drops-events
gcloud storage buckets add-iam-policy-binding "gs://$BUCKET" \
  --member="serviceAccount:$SA" --role=roles/storage.objectUser
gcloud artifacts repositories create drops --repository-format=docker --location="$REGION"
gcloud auth configure-docker "$REGION-docker.pkg.dev"
docker build --load --platform linux/amd64 -f examples/duckdb-cloud-run/Dockerfile -t "$IMAGE" .
docker push "$IMAGE"
gcloud run deploy "$SERVICE" --image="$IMAGE" --region="$REGION" \
  --service-account="$SA" --set-env-vars="BUCKET=$BUCKET,DB_KEY=db/events.duckdb" \
  --no-allow-unauthenticated --min-instances=0 --max-instances=1 \
  --concurrency=1 --cpu=1 --memory=2Gi --timeout=60s --cpu-throttling
```

Grant the calling identity roles/run.invoker on the service. With that
identity active, run the following against a new database.

```sh
URL=$(gcloud run services describe "$SERVICE" --region="$REGION" --format='value(status.url)')
TOKEN=$(gcloud auth print-identity-token)
curl -fsS -H "Authorization: Bearer $TOKEN" "$URL/healthz"
curl -fsS -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"id":"first-event"}' "$URL/events"
curl -fsS -H "Authorization: Bearer $TOKEN" "$URL/events/count"
# {"count":1}
```

POST returns 204. A retry with the same ID is idempotent. On HTTP 409,
retry the whole POST with that ID. A 507 means the snapshot is too large.

## Cache behavior

The service uses duckdbgcs for the database snapshot. A warm read checks
RAM, then local disk, then the bucket. A disk hit refills RAM. The first
read after one hour checks the object generation and downloads only a
changed file. Each write starts from GCS, checkpoints and closes DuckDB,
then publishes conditionally. The upload attempt invalidates both local
tiers. Other instances may serve a previous generation until their TTL
expires. With zero minimum instances a cold start loses both tiers.

The 100 MiB cap applies to the snapshot. Cloud Run's writable filesystem
uses instance RAM. Budget for the RAM copy, disk copy, temporary file,
WAL, upload buffers and query execution. The sample uses one concurrent
request and one instance for a small workload. Use a dedicated bucket
and account for retained generations, image storage and logs in costs.
The separate cache.LoadJSON API in docs/caching.md is available for query
results. This example caches the snapshot only so a result cannot outlive
the snapshot that produced it.
