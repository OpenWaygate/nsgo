### Changed

- `nsgo check -target` vets up to half the CPUs' worth of targets at once by default, splitting the compile workers among them, skips repeated `go fix` passes over the same files, and caches the compiled watchOS host between builds (#4268 by @OpenWaygate).
