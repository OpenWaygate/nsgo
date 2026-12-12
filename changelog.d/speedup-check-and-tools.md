### Changed

- Scale `nsgo check` target concurrency (`-jobs 0`) to half the CPUs with `compileWorkers(slots)` per invocation, deduplicate `go fix -diff` across identical `GOOS` and target tags, and cache compiled watchOS host objects under `os.UserCacheDir()/nsgo/watch`.
