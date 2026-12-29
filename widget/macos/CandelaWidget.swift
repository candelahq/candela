// Candela menu bar widget: today's spend, budget and usage by model.
// It only talks to the local candela proxy, which handles sign-in.
import SwiftUI

// Reply of candela.v1.UserService/GetMyBudget. Protobuf JSON leaves out fields
// that are zero or false and sends 64-bit integers as strings, hence the optionals.
struct Reply: Decodable {
    let budget: Budget?
    let activeGrants: [Grant]?
    let totalRemainingUsd: Double?
    let budgetRemainingUsd: Double?
    let tokensUsedToday: String?
    let forecast: Forecast?
    let periodResetsAt: String?

    /// What was charged to the recurring budget in its current period.
    var budgetSpent: Double { budget?.spentUsd ?? 0 }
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

    /// Period keys look like 2026-12-29, 2026-W52 or 2026-12.
    var isDaily: Bool { (budget?.periodKey ?? "2026-12-29").count == 10 }
    var periodName: String { isDaily ? "today" : budget?.periodKey?.contains("W") == true ? "this week" : "this month" }

    /// Grants are charged once the budget runs out, and their spend is not in
    /// budgetSpent. A weekly or monthly budget also covers more than today.
    /// In those cases today's total has to come from GetMyUsage.
    var budgetCoversToday: Bool {
        limit > 0 && isDaily && budgetSpent < limit - 0.000_001
            && !(activeGrants ?? []).contains { ($0.spentUsd ?? 0) > 0 }
    }
    var balance: String {
        if isOver { return "Budget used up" }
        if limit <= 0, remaining <= 0 { return "No budget set" }
        if (budgetRemainingUsd ?? 0) <= 0 { return "\(usd(remaining)) left in grants" }
        let grants = extra > 0.005 ? ", including \(usd(extra)) extra" : ""
        return "\(usd(remaining)) left" + (isDaily ? "" : " \(periodName)") + grants + (willExceed ? ". On pace to go over." : "")
    }
    /// The server works out the forecast from budgetSpent, as a daily figure.
    var usableForecast: Forecast? { budgetCoversToday ? forecast : nil }
    var willExceed: Bool { usableForecast?.willExceedBudget ?? false }
}

struct Budget: Decodable {
    let limitUsd: Double?
    let spentUsd: Double?
    let periodKey: String?
}

struct Grant: Decodable {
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
    let totalCostUsd: Double?
    let totalInputTokens: String?
    let totalOutputTokens: String?

    var totalTokens: Int { (Int(totalInputTokens ?? "") ?? 0) + (Int(totalOutputTokens ?? "") ?? 0) }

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
    @Published var spentToday = 0.0
    @Published var tokensToday = 0
    @Published var updated: Date?
    @Published var error: String?

    // Model usage is a heavier query, so it is loaded only when it is looked at.
    @Published var models: [ModelRow]?
    @Published var modelsError: String?
    @Published var modelsOpen: Bool { didSet { save(); loadModels() } }
    @Published var span: Span { didSet { save(); models = nil; modelsError = nil; loadModels() } }

    private let base: String
    private var timer: Timer?
    private var observers: [NSObjectProtocol] = []
    private var panelOpen = false
    private var modelsStart: Date?
    // Requests can overlap; only the latest of each kind may change what is shown.
    private var budgetRequest = 0
    private var modelsRequest = 0

    init(base custom: String? = nil) {
        let d = UserDefaults.standard
        base = custom ?? d.string(forKey: "base") ?? "http://127.0.0.1:8181"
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
            Task { @MainActor in
                if self.panelOpen { self.refreshAll() } else { await self.refresh() }
            }
        }
        // The panel is the key window for as long as it is open.
        for (name, open) in [(NSWindow.didBecomeKeyNotification, true), (NSWindow.didResignKeyNotification, false)] {
            observers.append(NotificationCenter.default.addObserver(forName: name, object: nil, queue: .main) { _ in
                Task { @MainActor in
                    self.panelOpen = open
                    if open { self.refreshAll() }
                }
            })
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

    private func usage(from start: Date) async throws -> Usage {
        let range = ["start": start.formatted(.iso8601), "end": Date().formatted(.iso8601)]
        return try await call("DashboardService/GetMyUsage", ["timeRange": range])
    }

    func refresh() async {
        budgetRequest += 1
        let request = budgetRequest
        do {
            let r: Reply = try await call("UserService/GetMyBudget")
            let total = r.budgetCoversToday ? nil : try await usage(from: Span.today.start)
            guard request == budgetRequest else { return }
            reply = r
            spentToday = total.map { $0.totalCostUsd ?? 0 } ?? r.budgetSpent
            tokensToday = total?.totalTokens ?? r.tokensToday
            updated = Date()
            error = nil
        } catch {
            guard request == budgetRequest else { return }
            self.error = (error as? Failure)?.message ?? "Something went wrong"
        }
    }

    func refreshModels() async {
        modelsRequest += 1
        let request = modelsRequest
        let start = span.start
        if start != modelsStart { models = nil }  // a new UTC day or another period
        do {
            let u = try await usage(from: start)
            guard request == modelsRequest else { return }
            models = u.rows
            modelsStart = start
            modelsError = nil
        } catch {
            guard request == modelsRequest else { return }
            modelsError = (error as? Failure)?.message ?? "Something went wrong"
        }
    }

    var title: String {
        guard reply != nil else { return "–" }
        return usd(spentToday) + (error == nil ? "" : " ?")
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
                row("Used today", tokens(model.tokensToday))
                if let f = r.usableForecast {
                    row("Burn rate", usd(f.burnRateUsdPerHour ?? 0) + "/hour")
                    row("Projected today", usd(f.projectedEodSpendUsd ?? 0))
                    row("Daily average", usd(f.avgDailySpendUsd ?? 0))
                }
                if r.limit > 0, r.isDaily, let t = r.resets { row("Budget resets", t.formatted(date: .omitted, time: .shortened)) }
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
                Text(usd(model.spentToday)).font(.system(size: 30, weight: .semibold)).monospacedDigit()
                if r.limit > 0, r.isDaily { Text("of \(usd(r.limit))").foregroundStyle(.secondary) }
            }
            if r.limit > 0 {
                let used = r.isDaily ? model.spentToday : r.budgetSpent
                bar(used / max(used + r.remaining, 0.01), warn ? .red : .accentColor)
            }
            Text(r.balance).font(.callout).foregroundStyle(warn ? .red : .secondary)
        }
    }

    func history(_ all: [Day]) -> some View {
        let days = Array(all.sorted { $0.date > $1.date }.prefix(7))
        let top = max(days.map(\.spend).max() ?? 0, 0.01)
        return VStack(alignment: .leading, spacing: 8) {
            Text("Charged to budget, recent days (UTC)").font(.callout).foregroundStyle(.secondary)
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
    static func fail(_ message: String) -> Never {
        FileHandle.standardError.write(Data((message + "\n").utf8))
        exit(1)
    }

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
            guard let rep = v.bitmapImageRepForCachingDisplay(in: v.bounds) else { fail("Can't render the panel") }
            v.cacheDisplay(in: v.bounds, to: rep)
            guard let png = rep.representation(using: .png, properties: [:]) else { fail("Can't create the PNG") }
            do { try png.write(to: URL(fileURLWithPath: a[i + 1])) }
            catch { fail("Can't write \(a[i + 1]): \(error.localizedDescription)") }
            return
        }
        CandelaWidget.main()
    }
}
#endif
