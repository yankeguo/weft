# Embedded `models.dev` Snapshot Directory

This directory holds the optional build-time `models.dev` catalog snapshot (`api.json.gz`) embedded into the `weft` binary as an offline/network-failure fallback.

The snapshot file is intentionally gitignored because `models.dev/api.json` is large and updated frequently. Generate it locally before building with:

```bash
go generate ./internal/modelsdev
```

Docker and CI release builds run this step automatically.
