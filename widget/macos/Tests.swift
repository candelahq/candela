// Tests for how the widget reads Candela's replies. Run with ./test.sh.
import Foundation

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

    static func main() throws {
        let normal: Reply = try decode("""
            {"budget":{"limitUsd":50,"spentUsd":12},"totalRemainingUsd":38,"budgetRemainingUsd":38,
             "tokensUsedToday":"4272000","forecast":{"burnRateUsdPerHour":0.75},"periodResetsAt":"2026-12-30T00:00:00Z"}
            """)
        expect("spent", normal.spent, 12)
        expect("remaining", normal.remaining, 38)
        expect("no grant", normal.extra, 0)
        expect("64-bit integers arrive as strings", normal.tokensToday, 4_272_000)
        expect("reset time", normal.resets, Date(timeIntervalSince1970: 1_798_588_800))
        expect("missing bool is false", normal.willExceed, false)
        expect("not over", normal.isOver, false)

        // Protobuf JSON leaves out zeros: no spend yet, and nothing left.
        let unspent: Reply = try decode(#"{"budget":{"limitUsd":50},"totalRemainingUsd":50,"budgetRemainingUsd":50}"#)
        expect("missing spend is zero", unspent.spent, 0)
        expect("unspent is not over", unspent.isOver, false)
        let over: Reply = try decode(#"{"budget":{"limitUsd":50,"spentUsd":50.4}}"#)
        expect("missing remaining is over", over.isOver, true)
        let empty: Reply = try decode("{}")
        expect("no budget is not over", empty.isOver, false)

        let grant: Reply = try decode(#"{"budget":{"limitUsd":50,"spentUsd":50},"totalRemainingUsd":20}"#)
        expect("grant", grant.extra, 20)
        expect("a grant keeps the budget open", grant.isOver, false)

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
        let none: Usage = try decode("{}")
        expect("no usage", none.rows.count, 0)

        expect("today starts at 00:00 UTC", Int(Span.today.start.timeIntervalSince1970) % 86400, 0)
        expect("small count", tokens(999), "999 tokens")
        expect("thousands", tokens(584_595), "585K tokens")
        expect("rounds up to millions", tokens(999_999), "1.0M tokens")

        if failures > 0 { exit(1) }
        print("All widget tests passed")
    }
}
