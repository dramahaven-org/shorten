# Shorten provider repository

- This checkout owns only the Shorten API, catalogue scraper/importer and tests.
- Run `go test ./...` and `go vet ./...` before committing.
- Keep user sessions, database contents, media and secrets out of Git and logs.
- Deployments replace only the Shorten service and use the shared host deploy lock.
- Keep public catalogue discovery paced and treat provider failure as incomplete data.
