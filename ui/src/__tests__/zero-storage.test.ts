import { describe, it, expect } from "vitest";
import fs from "node:fs";
import path from "node:path";

function collectSourceFiles(dir: string): string[] {
  const results: string[] = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name === "__tests__" || entry.name === "node_modules" || entry.name === "gen") {
        continue;
      }
      results.push(...collectSourceFiles(full));
    } else if (
      (entry.name.endsWith(".ts") || entry.name.endsWith(".tsx")) &&
      !entry.name.endsWith(".test.ts") &&
      !entry.name.endsWith(".test.tsx")
    ) {
      results.push(full);
    }
  }
  return results;
}

describe("ADR-0003 Zero Browser Storage & Zero Firebase compliance", () => {
  const srcRoot = path.resolve(__dirname, "..");
  const files = collectSourceFiles(srcRoot);

  it("contains zero localStorage, sessionStorage, document.cookie, or firebase references in runtime UI code", () => {
    const violations: string[] = [];
    const forbidden = [
      /\blocalStorage\b/,
      /\bsessionStorage\b/,
      /\bdocument\.cookie\b/,
      /\bfirebase\b/i,
    ];

    for (const file of files) {
      const content = fs.readFileSync(file, "utf8");
      for (const pattern of forbidden) {
        if (pattern.test(content)) {
          violations.push(`${path.relative(srcRoot, file)} matches ${pattern}`);
        }
      }
    }

    expect(violations).toEqual([]);
  });

  it("does not include firebase in package.json dependencies", () => {
    const pkgPath = path.resolve(srcRoot, "..", "package.json");
    const pkg = JSON.parse(fs.readFileSync(pkgPath, "utf8")) as {
      dependencies?: Record<string, string>;
      devDependencies?: Record<string, string>;
    };
    expect(pkg.dependencies?.firebase).toBeUndefined();
    expect(pkg.devDependencies?.firebase).toBeUndefined();
  });
});
