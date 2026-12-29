// Candela menu bar widget: today's spend, budget and usage by model.
// It only talks to the local candela proxy, which handles sign-in.
import SwiftUI

// Reply of candela.v1.UserService/GetMyBudget. Protobuf JSON leaves out fields
// that are zero or false and sends 64-bit integers as strings, hence the optionals.
struct Reply: Decodable {
    let budget: Budget?
    let totalRemainingUsd: Double?
    let budgetRemainingUsd: Double?
    let tokensUsedToday: String?
    let forecast: Forecast?
    let periodResetsAt: String?

    var spent: Double { budget?.spentUsd ?? 0 }
    var limit: Double { budget?.limitUsd ?? 0 }
    var remaining: Double { totalRemainingUsd ?? 0 }
    /// Temporary budget grants, on top of the normal daily limit.
    var extra: Double { max(remaining - (budgetRemainingUsd ?? 0), 0) }
    var tokensToday: Int { tokensUsedToday.flatMap { Int($0) } ?? 0 }
    var resets: Date? {
        guard let p = periodResetsAt else { return nil }
        return try? Date(p, strategy: .iso8601)
    }
    var isOver: Bool { limit > 0 && remaining <= 0 }
    var willExceed: Bool { forecast?.willExceedBudget ?? false }
}

struct Budget: Decodable {
    let limitUsd: Double?
    let spentUsd: Double?
}

struct Forecast: Decodable {
    let burnRateUsdPerHour: Double?
    let projectedEodSpendUsd: Double?
    let willExceedBudget: Bool?
    let avgDailySpendUsd: Double?
    let spendHistory: [Day]?
}

struct Day: Decodable, Identifiable {
    let date: String
    let spendUsd: Double?
    let tokenCount: String?
    var id: String { date }
    var spend: Double { spendUsd ?? 0 }
}

// Reply of candela.v1.DashboardService/GetMyUsage. It is marked deprecated in
// favour of GetDashboardData, but that one returns everyone's usage to admins.
struct Usage: Decodable {
    struct Entry: Decodable {
        let model: String?
        let callCount: String?
        let inputTokens: String?
        let outputTokens: String?
        let costUsd: Double?
    }
    let models: [Entry]?

    /// One row per model: Candela lists a model once per provider route.
    var rows: [ModelRow] {
        var out: [String: ModelRow] = [:]
        for e in models ?? [] {
            let name = e.model ?? "unknown"
            var r = out[name] ?? ModelRow(name: name)
            r.cost += e.costUsd ?? 0
            r.calls += Int(e.callCount ?? "") ?? 0
            r.tokens += (Int(e.inputTokens ?? "") ?? 0) + (Int(e.outputTokens ?? "") ?? 0)
            out[name] = r
        }
        return out.values.sorted { ($0.cost, $0.calls, $1.name) > ($1.cost, $1.calls, $0.name) }
    }
}

struct ModelRow: Identifiable {
    let name: String
    var cost = 0.0, calls = 0, tokens = 0
    var id: String { name }
}

enum Span: String, CaseIterable {
    case today = "Today", week = "7 days"
    /// Candela's days start at 00:00 UTC.
    var start: Date {
        let day = (Date().timeIntervalSince1970 / 86400).rounded(.down) - (self == .week ? 6 : 0)
        return Date(timeIntervalSince1970: day * 86400)
    }
}

func usd(_ v: Double) -> String { String(format: "$%.2f", v) }
func tokens(_ n: Int) -> String {
    n >= 999_500 ? String(format: "%.1fM tokens", Double(n) / 1e6)
        : n >= 1000 ? "\(Int((Double(n) / 1000).rounded()))K tokens" : "\(n) tokens"
}

@MainActor final class Model: ObservableObject {
    @Published var reply: Reply?
    @Published var updated: Date?
    @Published var error: String?

    // Model usage is a heavier query, so it is loaded only when it is looked at.
    @Published var models: [ModelRow]?
    @Published var modelsError: String?
    @Published var modelsOpen: Bool { didSet { save(); loadModels() } }
    @Published var span: Span { didSet { save(); models = nil; loadModels() } }

    private let base: String
    private var timer: Timer?
    private var opened: NSObjectProtocol?

    init() {
        let d = UserDefaults.standard
        base = d.string(forKey: "base") ?? "http://127.0.0.1:8181"
        modelsOpen = d.bool(forKey: "modelsOpen")
        span = Span(rawValue: d.string(forKey: "span") ?? "") ?? .today
    }

    private func save() {
        UserDefaults.standard.set(modelsOpen, forKey: "modelsOpen")
        UserDefaults.standard.set(span.rawValue, forKey: "span")
    }

    func start() {
        Task { await refresh() }
        timer = Timer.scheduledTimer(withTimeInterval: 60, repeats: true) { _ in
            Task { @MainActor in await self.refresh() }
        }
        // The panel becomes the key window each time it is opened.
        opened = NotificationCenter.default.addObserver(
            forName: NSWindow.didBecomeKeyNotification, object: nil, queue: .main
        ) { _ in
            Task { @MainActor in self.refreshAll() }
        }
    }

    func refreshAll() {
        Task { await refresh() }
        loadModels()
    }

    private func loadModels() {
        if modelsOpen { Task { await refreshModels() } }
    }

    struct Failure: Error { let message: String }

    private func call<T: Decodable>(_ method: String, _ body: [String: Any] = [:]) async throws -> T {
        guard let url = URL(string: base + "/candela.v1." + method) else { throw Failure(message: "Invalid Candela address") }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData)
        req.timeoutInterval = 15
        req.httpMethod = "POST"
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = try JSONSerialization.data(withJSONObject: body)
        let data: Data, resp: URLResponse
        do { (data, resp) = try await URLSession.shared.data(for: req) }
        catch { throw Failure(message: "Can't reach the local Candela proxy") }
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard code == 200 else {
            throw Failure(message: code == 401 ? "Not signed in (run candela auth login)" : "Candela returned HTTP \(code)")
        }
        do { return try JSONDecoder().decode(T.self, from: data) }
        catch { throw Failure(message: "Unexpected response from Candela") }
    }

    func refresh() async {
        do {
            reply = try await call("UserService/GetMyBudget")
            updated = Date()
            error = nil
        } catch { self.error = (error as? Failure)?.message ?? "Something went wrong" }
    }

    func refreshModels() async {
        let asked = span
        let range = ["start": asked.start.formatted(.iso8601), "end": Date().formatted(.iso8601)]
        do {
            let u: Usage = try await call("DashboardService/GetMyUsage", ["timeRange": range])
            guard asked == span else { return }  // switched while loading
            models = u.rows
            modelsError = nil
        } catch {
            guard asked == span else { return }
            modelsError = (error as? Failure)?.message ?? "Something went wrong"
        }
    }

    var title: String {
        guard let reply else { return "–" }
        return usd(reply.spent) + (error == nil ? "" : " ?")
    }
    var symbol: String {
        error != nil || reply?.willExceed == true || reply?.isOver == true ? "exclamationmark.triangle" : "flame"
    }
}

struct Panel: View {
    @ObservedObject var model: Model
    @State private var showAll = false

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            if let e = model.error {
                Label(e, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(.orange).font(.callout)
            }
            if let r = model.reply {
                today(r)
                Divider()
                row("Used today", tokens(r.tokensToday))
                if let f = r.forecast {
                    row("Burn rate", usd(f.burnRateUsdPerHour ?? 0) + "/hour")
                    row("Projected today", usd(f.projectedEodSpendUsd ?? 0))
                    row("Daily average", usd(f.avgDailySpendUsd ?? 0))
                }
                if let t = r.resets { row("Budget resets", t.formatted(date: .omitted, time: .shortened)) }
                if let h = r.forecast?.spendHistory, !h.isEmpty { Divider(); history(h) }
                Divider()
                byModel
            } else if model.error == nil {
                Text("Loading…").foregroundStyle(.secondary)
            }
            Divider()
            HStack {
                if let u = model.updated {
                    Text("Updated \(u.formatted(date: .omitted, time: .shortened))")
                        .font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                Button("Refresh") { model.refreshAll() }
                Button("Quit") { NSApp.terminate(nil) }
            }.buttonStyle(.borderless).font(.callout)
        }
        .padding(16).frame(width: 290)
    }

    func today(_ r: Reply) -> some View {
        let warn = r.isOver || r.willExceed
        return VStack(alignment: .leading, spacing: 6) {
            Text("Spent today").font(.callout).foregroundStyle(.secondary)
            HStack(alignment: .firstTextBaseline) {
                Text(usd(r.spent)).font(.system(size: 30, weight: .semibold)).monospacedDigit()
                if r.limit > 0 { Text("of \(usd(r.limit))").foregroundStyle(.secondary) }
            }
            if r.limit > 0 {
                bar(r.spent / (r.limit + r.extra), warn ? .red : .accentColor)
                Text(r.isOver ? "Budget used up"
                    : "\(usd(r.remaining)) left" + (r.extra > 0.005 ? ", including \(usd(r.extra)) extra" : "")
                        + (r.willExceed ? ". On pace to go over." : ""))
                    .font(.callout).foregroundStyle(warn ? .red : .secondary)
            } else {
                Text("No budget set").font(.callout).foregroundStyle(.secondary)
            }
        }
    }

    func history(_ all: [Day]) -> some View {
        let days = Array(all.sorted { $0.date > $1.date }.prefix(7))
        let top = max(days.map(\.spend).max() ?? 0, 0.01)
        return VStack(alignment: .leading, spacing: 8) {
            Text("Recent days (UTC)").font(.callout).foregroundStyle(.secondary)
            ForEach(days) { d in
                VStack(spacing: 3) {
                    HStack {
                        Text(d.date.suffix(5))
                        if let t = d.tokenCount.flatMap({ Int($0) }) { Text(tokens(t)).foregroundStyle(.secondary) }
                        Spacer()
                        Text(usd(d.spend))
                    }.font(.callout).monospacedDigit()
                    bar(d.spend / top, .accentColor.opacity(0.6), height: 4)
                }
            }
        }
    }

    @ViewBuilder var byModel: some View {
        VStack(alignment: .leading, spacing: 10) {
            Button { model.modelsOpen.toggle() } label: {
                HStack {
                    Text("Usage by model")
                    Spacer()
                    Image(systemName: "chevron.right").font(.caption)
                        .rotationEffect(.degrees(model.modelsOpen ? 90 : 0))
                }.contentShape(Rectangle())
            }.buttonStyle(.plain).accessibilityValue(model.modelsOpen ? "Expanded" : "Collapsed")
            if model.modelsOpen {
                Picker("Period", selection: $model.span) {
                    ForEach(Span.allCases, id: \.self) { Text($0.rawValue) }
                }.pickerStyle(.segmented).labelsHidden()
                if let e = model.modelsError {
                    Text(e).font(.callout).foregroundStyle(.orange)
                }
                if let rows = model.models {
                    if rows.isEmpty { Text("No usage yet").font(.callout).foregroundStyle(.secondary) }
                    let top = max(rows.first?.cost ?? 0, 0.01)
                    ForEach(showAll ? rows : Array(rows.prefix(5))) { m in
                        VStack(alignment: .leading, spacing: 3) {
                            HStack {
                                Text(m.name).lineLimit(1).truncationMode(.middle)
                                Spacer()
                                Text(m.cost > 0 && m.cost < 0.01 ? "<$0.01" : usd(m.cost)).monospacedDigit()
                            }.font(.callout)
                            bar(m.cost / top, .accentColor.opacity(0.6), height: 4)
                            Text("\(m.calls) \(m.calls == 1 ? "call" : "calls"), \(tokens(m.tokens))")
                                .font(.caption).foregroundStyle(.secondary)
                        }
                    }
                    if rows.count > 5 {
                        Button(showAll ? "Show fewer" : "Show all \(rows.count)") { showAll.toggle() }
                            .buttonStyle(.borderless).font(.callout)
                    }
                } else if model.modelsError == nil {
                    Text("Loading…").font(.callout).foregroundStyle(.secondary)
                }
            }
        }
    }

    func bar(_ fraction: Double, _ color: Color, height: CGFloat = 8) -> some View {
        GeometryReader { g in
            ZStack(alignment: .leading) {
                Capsule().fill(.primary.opacity(0.12))
                Capsule().fill(color).frame(width: g.size.width * min(max(fraction, 0), 1))
            }
        }.frame(height: height)
    }

    func row(_ k: String, _ v: String) -> some View {
        HStack { Text(k).foregroundStyle(.secondary); Spacer(); Text(v).monospacedDigit() }
    }
}

struct CandelaWidget: App {
    @StateObject private var model: Model
    init() {
        let m = Model()
        m.start()
        _model = StateObject(wrappedValue: m)
    }
    var body: some Scene {
        MenuBarExtra {
            Panel(model: model)
        } label: {
            Image(systemName: model.symbol)
            Text(model.title)
        }.menuBarExtraStyle(.window)
    }
}

#if !TESTING
@main struct Main {
    @MainActor static func main() async {
        // --snapshot <file.png>: render the panel once and exit, for checking changes.
        let a = CommandLine.arguments
        if let i = a.firstIndex(of: "--snapshot"), i + 1 < a.count {
            let m = Model()
            await m.refresh()
            if m.modelsOpen { await m.refreshModels() }
            print("models:", m.models?.map { "\($0.name) \($0.cost) \($0.calls)" } ?? [], m.modelsError ?? "")
            print("title:", m.title, "| error:", m.error ?? "none")
            let v = NSHostingView(rootView: Panel(model: m).background(.white).environment(\.colorScheme, .light))
            v.frame.size = v.fittingSize
            v.layoutSubtreeIfNeeded()
            if let rep = v.bitmapImageRepForCachingDisplay(in: v.bounds) {
                v.cacheDisplay(in: v.bounds, to: rep)
                let png = rep.representation(using: .png, properties: [:])
                try? png?.write(to: URL(fileURLWithPath: a[i + 1]))
            }
            return
        }
        CandelaWidget.main()
    }
}
#endif
