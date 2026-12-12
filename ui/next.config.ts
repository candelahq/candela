import type { NextConfig } from "next";

const nextConfig: NextConfig = {
  // Standalone mode — produces a minimal Node.js server in .next/standalone.
  // Includes only the necessary node_modules for production.
  output: "standalone",

  // Proxy API calls to the Go backend (runs as a sidecar in the same container).
  async rewrites() {
    const backendUrl = process.env.BACKEND_URL || "http://localhost:8080";
    return {
      // "beforeFiles" rewrites are checked before pages/public files.
      beforeFiles: [
        // BFF OIDC authentication endpoints
        {
          source: "/auth/:path*",
          destination: `${backendUrl}/auth/:path*`,
        },
        // ConnectRPC services (paths like /candela.v1.UserService/Method)
        {
          source: "/candela.v1.:service/:method*",
          destination: `${backendUrl}/candela.v1.:service/:method*`,
        },
        // Backend REST APIs (budget forecast, model limits, task budgets)
        {
          source: "/api/v1/:path*",
          destination: `${backendUrl}/api/v1/:path*`,
        },
        // LLM proxy routes
        {
          source: "/proxy/:path*",
          destination: `${backendUrl}/proxy/:path*`,
        },
        // LM Studio compat routes (OpenAI-compatible + native API)
        {
          source: "/v1/:path*",
          destination: `${backendUrl}/v1/:path*`,
        },
        {
          source: "/api/v0/:path*",
          destination: `${backendUrl}/api/v0/:path*`,
        },
        // Health checks
        {
          source: "/healthz",
          destination: `${backendUrl}/healthz`,
        },
        {
          source: "/readyz",
          destination: `${backendUrl}/readyz`,
        },
      ],
    };
  },
};

export default nextConfig;
