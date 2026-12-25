# Receiver delivery monitor for macOS

This menu-bar utility reads the public HTTPS observers feed every 15 seconds.
It uses the reported observation time, including the age of the feed itself.
After two minutes without fresh observations, a floating warning names the
affected stations. It clears when delivery resumes. Closing the warning leaves
the menu indicator visible. If the entire feed is unavailable for two minutes,
a separate warning reports that the monitor cannot verify the receivers.

Use public station IDs and distinct display names. The program holds times in
memory only. It has no account credentials or outbound notification service.
A sleeping Mac cannot monitor the feed. It checks again when it wakes.

From this directory, compile and run the tests and the monitor with Swift.

```sh
swiftc Watch.swift WatchTests.swift -o /tmp/uplink-watch-tests
/tmp/uplink-watch-tests
swiftc -O Watch.swift main.swift -o /tmp/uplink-watch
/tmp/uplink-watch https://collector.example.invalid/gnss/api/v2/observers roof "Roof" yard "Yard"
```

To start at login, install the executable under your account and use its full
path and the same arguments in a user LaunchAgent with RunAtLoad. The menu
includes a quit action. Keep login-specific station lists outside the source tree.
