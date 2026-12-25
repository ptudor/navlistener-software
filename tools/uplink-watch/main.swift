import AppKit

// Local display only. Never send an alarm to a messaging or mail service.
@MainActor final class Monitor: NSObject, NSApplicationDelegate {
    let endpoint: URL
    var watch: Watch
    let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    let session = URLSession(configuration: .ephemeral)
    var busy = false
    var panel: NSPanel?
    var timer: Timer?

    override init() {
        let args = CommandLine.arguments
        guard args.count >= 4, args.count.isMultiple(of: 2),
              let url = URL(string: args[1]), url.scheme == "https", url.host != nil,
              url.user == nil, url.password == nil else {
            fatalError("Usage: uplink-watch HTTPS_OBSERVER_URL STATION LABEL [STATION LABEL ...]")
        }
        endpoint = url
        var names: [String: String] = [:]
        for i in stride(from: 2, to: args.count, by: 2) { names[args[i]] = args[i+1] }
        watch = Watch(names: names, started: Date().timeIntervalSince1970)
        super.init()
    }

    func applicationDidFinishLaunching(_ notification: Notification) {
        item.button?.title = "GNSS …"
        timer = Timer.scheduledTimer(withTimeInterval: 15, repeats: true) { [weak self] _ in
            Task { @MainActor in self?.poll() }
        }
        NSWorkspace.shared.notificationCenter.addObserver(self, selector: #selector(poll),
            name: NSWorkspace.didWakeNotification, object: nil)
        poll()
    }

    @objc func poll() {
        guard !busy else { return }
        busy = true
        Task {
            defer { busy = false }
            let sample: [String: Double]?
            do {
                let request = URLRequest(url: endpoint, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 10)
                let (data, response) = try await session.data(for: request)
                guard let http = response as? HTTPURLResponse, http.statusCode == 200, response.url == endpoint else {
                    throw URLError(.badServerResponse)
                }
                sample = try JSONDecoder().decode(ObserverFeed.self, from: data)
                    .timestamps(now: Date().timeIntervalSince1970)
            } catch { sample = nil }
            display(sample)
        }
    }

    func display(_ sample: [String: Double]?) {
        let now = Date().timeIntervalSince1970
        let raise = watch.update(sample, now: now)
        let affected = watch.alarms.sorted().joined(separator: ", ")
        let ok = affected.isEmpty
        let status = ok ? (sample == nil ? "Rechecking feed" : "Last observations") : affected
        let lines = watch.lines(at: now)
        item.button?.title = ok ? (sample == nil || watch.latest.count < watch.names.count ? "GNSS …" : "GNSS ✓") : "⚠ GNSS"
        item.button?.toolTip = ([status] + lines).joined(separator: "\n")
        let menu = NSMenu()
        menu.addItem(withTitle: status, action: nil, keyEquivalent: "")
        menu.addItem(.separator())
        for line in lines { menu.addItem(withTitle: line, action: nil, keyEquivalent: "") }
        menu.addItem(.separator())
        menu.addItem(withTitle: "Check now", action: #selector(poll), keyEquivalent: "r").target = self
        menu.addItem(withTitle: "Quit until next login", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        item.menu = menu
        if ok || raise { panel?.orderOut(nil); panel = nil }
        guard raise, let screen = NSScreen.main else { return }
        let box = screen.visibleFrame
        let frame = NSRect(x: box.maxX - 390, y: box.maxY - 135, width: 370, height: 118)
        let alert = NSPanel(contentRect: frame, styleMask: [.nonactivatingPanel, .titled, .closable],
                            backing: .buffered, defer: false)
        alert.title = "NavListen · Receiver warning"
        alert.hidesOnDeactivate = false
        alert.level = .floating
        alert.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary]
        let label = NSTextField(wrappingLabelWithString: watch.lastFeed == nil || now - (watch.lastFeed ?? now) >= Watch.timeout
            ? "Cannot verify receiver status. The collector feed has been unavailable for two minutes."
            : "No fresh observations for at least two minutes.\n\n" + affected)
        label.frame = NSRect(x: 18, y: 10, width: 334, height: 92)
        label.font = .systemFont(ofSize: 15, weight: .medium)
        alert.contentView?.addSubview(label)
        panel = alert
        alert.orderFrontRegardless()
    }
}

MainActor.assumeIsolated {
    let app = NSApplication.shared
    app.setActivationPolicy(.accessory)
    let monitor = Monitor()
    app.delegate = monitor
    withExtendedLifetime(monitor) { app.run() }
}
