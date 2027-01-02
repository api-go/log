# Log collector

## v1.5.28

Requires Go 1.25.0 or newer. golang.org/x/crypto v0.55.0, golang.org/x/sys v0.47.0.


Install with `go get github.com/api-go/log/collector@v1.5.28`. The import path is unchanged. Use log v1.5.28 or newer because earlier root modules contain the same package.

- Use Client.Run for rotating files or Client.SendFile for one archive. Server.ServeHTTP handles ingestion and queries. Derive per-app credentials with WriteCredential and configure query access separately.
- Client supports Events, Summary, Recent, RecentRange, RecentRangeField, RecentScoped and Tail. Check filters with ValidRecentRange and ValidLogFieldFilter.
- Use CallTopology for a time range, LatestTopology for a snapshot and StreamTopology for updates. Scope by source app and check Partial during warm-up.
- Check IndexPolicy.Valid before NewDailyIndex. Call Run and Close on shutdown. LocalDayRange resolves local dates and Client.Rebuild requests reindexing.
