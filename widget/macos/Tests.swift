// Tests for how the widget reads Candela's replies. Run with ./test.sh.
import Foundation

/// Answers the widget's requests from `handler`, which can wait before replying.
final class FakeProxy: URLProtocol {
    static let lock = NSLock()
    static var counts: [String: Int] = [:]
    /// Gets the method and how many times it was called before; returns delay, status and body.
    static var handler: (String, Int) -> (Double, Int, String) = { _, _ in (0, 200, "{}") }

    static func use(_ h: @escaping (String, Int) -> (Double, Int, String)) {
        lock.withLock { counts = [:]; handler = h }
    }
    override class func canInit(with request: URLRequest) -> Bool { request.url?.host == "fake" }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func stopLoading() {}
    override func startLoading() {
        let method = request.url!.lastPathComponent
        let (delay, status, body) = Self.lock.withLock {
            let n = Self.counts[method, default: 0]
            Self.counts[method] = n + 1
            return Self.handler(method, n)
        }
        DispatchQueue.global().asyncAfter(deadline: .now() + delay) { [self] in
            let r = HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: nil, headerFields: nil)!
            client?.urlProtocol(self, didReceive: r, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: Data(body.utf8))
            client?.urlProtocolDidFinishLoading(self)
        }
    }
}

@main struct Tests {
    static var failures = 0

    static func expect<T: Equatable>(_ name: String, _ got: T, _ want: T) {
        if got == want { return }
        failures += 1
        print("FAIL \(name): got \(got), want \(want)")
    }

    static func decode<T: Decodable>(_ json: String) throws -> T {
        try JSONDecoder().decode(T.self, from: Data(json.utf8))
    }

    static func main() async throws {
        let normal: Reply = try decode("""
            {"budget":{"limitUsd":50,"spentUsd":12},"totalRemainingUsd":38,"budgetRemainingUsd":38,
            "tokensUsedToday":"4272000","forecast":{"burnRateUsdPerHour":0.75},"periodResetsAt":"2026-12-30T00:00:00Z"}
            """)
        expect("spent", normal.budgetSpent, 12)
        expect("budget covers today", normal.budgetCoversToday, true)
        expect("remaining", normal.remaining, 38)
        expect("no grant", normal.extra, 0)
        expect("64-bit integers arrive as strings", normal.tokensToday, 4_272_000)
        expect("reset time", normal.resets, Date(timeIntervalSince1970: 1_798_588_800))
        expect("missing bool is false", normal.willExceed, false)
        expect("not over", normal.isOver, false)

        // Protobuf JSON leaves out zeros: no spend yet, and nothing left.
        let unspent: Reply = try decode(#"{"budget":{"limitUsd":50},"totalRemainingUsd":50,"budgetRemainingUsd":50}"#)
        expect("missing spend is zero", unspent.budgetSpent, 0)
        expect("unspent is not over", unspent.isOver, false)
        let over: Reply = try decode(#"{"budget":{"limitUsd":50,"spentUsd":50.4}}"#)
        expect("missing remaining is over", over.isOver, true)
        let empty: Reply = try decode("{}")
        expect("no budget is not over", empty.isOver, false)

        let grant: Reply = try decode(#"{"budget":{"limitUsd":50,"spentUsd":50},"totalRemainingUsd":20}"#)
        expect("grant", grant.extra, 20)
        expect("a grant keeps the budget open", grant.isOver, false)
        expect("only the grant is left", grant.balance, "$20.00 left in grants")
        expect("a used up budget hides grant spend", grant.budgetCoversToday, false)
        let raised: Reply = try decode(#"{"budget":{"limitUsd":80,"spentUsd":50},"activeGrants":[{"spentUsd":5}]}"#)
        expect("spent grants are not in the budget", raised.budgetCoversToday, false)
        let grantOnly: Reply = try decode(#"{"totalRemainingUsd":20,"grantsRemainingUsd":20}"#)
        expect("grant without a budget", grantOnly.balance, "$20.00 left in grants")
        expect("nothing at all", empty.balance, "No budget set")
        let weekly: Reply = try decode("""
            {"budget":{"limitUsd":200,"spentUsd":90,"periodKey":"2026-W53"},"totalRemainingUsd":110,"budgetRemainingUsd":110,
            "forecast":{"willExceedBudget":true}}
            """)
        expect("weekly spend is not today's", weekly.budgetCoversToday, false)
        expect("weekly balance, without the daily forecast", weekly.balance, "$110.00 left this week")

        let monthly: Reply = try decode("""
            {"budget":{"limitUsd":500,"spentUsd":350,"periodKey":"2026-12"},"totalRemainingUsd":150,"budgetRemainingUsd":150,
            "forecast":{"willExceedBudget":true}}
            """)
        expect("monthly is not daily", monthly.isDaily, false)
        expect("monthly period name", monthly.periodName, "this month")
        expect("monthly spend is not today's", monthly.budgetCoversToday, false)
        expect("monthly balance", monthly.balance, "$150.00 left this month")
        expect("monthly hides daily forecast", monthly.usableForecast == nil, true)
        expect("monthly does not trigger daily pace warning", monthly.willExceed, false)

        let extraPace: Reply = try decode("""
            {"budget":{"limitUsd":50,"spentUsd":30},"totalRemainingUsd":35,"budgetRemainingUsd":20,
            "forecast":{"willExceedBudget":true}}
            """)
        expect("daily with extra and pace warning", extraPace.balance, "$35.00 left, including $15.00 extra. On pace to go over.")
        let tinyExtra: Reply = try decode("""
            {"budget":{"limitUsd":50,"spentUsd":30},"totalRemainingUsd":20.005,"budgetRemainingUsd":20,
            "forecast":{"willExceedBudget":true}}
            """)
        expect("tiny extra within rounding threshold is omitted", tinyExtra.balance, "$20.00 left. On pace to go over.")

        let badReset: Reply = try decode(#"{"periodResetsAt":"not-a-date"}"#)
        expect("invalid reset time is nil", badReset.resets, nil)
        expect("missing reset time is nil", empty.resets, nil)

        let usage: Usage = try decode("""
            {"models":[
                {"model":"b","callCount":"1","inputTokens":"10","costUsd":1},
                {"model":"a","provider":"x","callCount":"2","inputTokens":"100","outputTokens":"5","costUsd":2},
                {"model":"b","provider":"y","callCount":"3","outputTokens":"7","costUsd":4},
                {"model":"free","callCount":"1"}]}
            """)
        expect("merged across providers, by cost", usage.rows.map(\.name), ["b", "a", "free"])
        expect("merged cost", usage.rows[0].cost, 5)
        expect("merged calls", usage.rows[0].calls, 4)
        expect("merged tokens", usage.rows[0].tokens, 17)
        let tiedUsage: Usage = try decode("""
            {"models":[
                {"model":"z-few","callCount":"1","costUsd":0.004},
                {"model":"a-many","callCount":"3","costUsd":0.004},
                {"model":"b-many","callCount":"3","costUsd":0.004},
                {"model":"no-cost","callCount":"2"}]}
            """)
        expect("ties break by calls then name", tiedUsage.rows.map(\.name), ["a-many", "b-many", "z-few", "no-cost"])
        expect("sub-cent cost preserved", tiedUsage.rows[0].cost, 0.004)
        let inputOnly: Usage = try decode(#"{"totalInputTokens":"123"}"#)
        expect("input-only total tokens", inputOnly.totalTokens, 123)
        let outputOnly: Usage = try decode(#"{"totalOutputTokens":"45"}"#)
        expect("output-only total tokens", outputOnly.totalTokens, 45)
        let none: Usage = try decode("{}")
        expect("no usage", none.rows.count, 0)

        expect("today starts at 00:00 UTC", Int(Span.today.start.timeIntervalSince1970) % 86400, 0)
        expect("small count", tokens(999), "999 tokens")
        expect("thousands", tokens(584_595), "585K tokens")
        expect("rounds up to millions", tokens(999_999), "1.0M tokens")

        try await refreshing()

        if failures > 0 { exit(1) }
        print("All widget tests passed")
    }

    @MainActor static func refreshing() async throws {
        URLProtocol.registerClass(FakeProxy.self)
        func budget(_ spent: Double) -> String {
            #"{"budget":{"limitUsd":50,"spentUsd":\#(spent)},"totalRemainingUsd":\#(70 - spent),"tokensUsedToday":"7"}"#
        }
        let m = Model(base: "http://fake")
        expect("initial title before refresh", m.title, "–")
        expect("initial symbol before refresh", m.symbol, "flame")

        FakeProxy.use { method, _ in (0, 200, method == "GetMyBudget" ? budget(12) : #"{"totalCostUsd":99}"#) }
        await m.refresh()
        expect("within budget", m.spentToday, 12)
        expect("within budget symbol", m.symbol, "flame")
        expect("no extra query within budget", FakeProxy.counts["GetMyUsage"] ?? 0, 0)

        FakeProxy.use { _, _ in
            (0, 200, #"{"budget":{"limitUsd":50,"spentUsd":40},"totalRemainingUsd":10,"forecast":{"willExceedBudget":true}}"#)
        }
        await m.refresh()
        expect("pace warning sets triangle symbol", m.symbol, "exclamationmark.triangle")

        FakeProxy.use { _, _ in (0, 200, #"{"budget":{"limitUsd":50,"spentUsd":50}}"#) }
        await m.refresh()
        expect("over budget sets triangle symbol", m.symbol, "exclamationmark.triangle")

        FakeProxy.use { _, _ in (0, 401, "") }
        await m.refresh()
        expect("401 auth message", m.error, "Not signed in (run candela auth login)")
        expect("error sets triangle symbol", m.symbol, "exclamationmark.triangle")

        FakeProxy.use { _, _ in (0, 200, "not json") }
        await m.refresh()
        expect("invalid json error message", m.error, "Unexpected response from Candela")

        let badURL = Model(base: "http://bad host")
        await badURL.refresh()
        expect("invalid base url error message", badURL.error, "Invalid Candela address")

        FakeProxy.use { method, _ in
            (0, 200, method == "GetMyBudget" ? budget(50) : #"{"totalCostUsd":62.5,"totalInputTokens":"10","totalOutputTokens":"5"}"#)
        }
        await m.refresh()
        expect("grant spend is included", m.spentToday, 62.5)
        expect("grant tokens are included", m.tokensToday, 15)

        // If the total can't be loaded, keep the last one and say so.
        FakeProxy.use { method, _ in method == "GetMyBudget" ? (0, 200, budget(50)) : (0, 503, "") }
        await m.refresh()
        expect("no partial total", m.title, "$62.50 ?")

        // The first request answers last, and must not win.
        FakeProxy.use { _, n in n == 0 ? (0.4, 200, budget(12)) : (0, 200, budget(15)) }
        let slow = Task { await m.refresh() }
        try await Task.sleep(for: .milliseconds(100))
        await m.refresh()
        await slow.value
        expect("older budget reply is dropped", m.spentToday, 15)

        FakeProxy.use { _, n in n == 0 ? (0.4, 503, "") : (0, 200, #"{"models":[{"model":"new"}]}"#) }
        let slowModels = Task { await m.refreshModels() }
        try await Task.sleep(for: .milliseconds(100))
        await m.refreshModels()
        await slowModels.value
        expect("older model failure is dropped", m.modelsError, nil)
        expect("newer models stay", m.models?.map(\.name), ["new"])

        FakeProxy.use { _, _ in (0, 503, "") }
        await m.refreshModels()
        expect("failure is shown", m.modelsError, "Candela returned HTTP 503")
        m.span = m.span == .today ? .week : .today
        expect("switching period clears the error", m.modelsError, nil)
    }
}
