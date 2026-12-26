import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, describe, expect, it, vi } from "vitest";
import { App } from "@/App";
import { AuthProvider } from "@/contexts/auth";
import { claims, makeToken } from "@/test/jwt";

afterEach(() => {
  vi.unstubAllGlobals();
});

describe("App routing", () => {
  // In a real browser the auth update can render before Login's own navigate()
  // commits, so this redirect decides where sign-in lands. jsdom orders the two
  // the other way round, hence an already-valid session here.
  it("sends a signed-in user from /login to the page they asked for", async () => {
    vi.stubGlobal("ResizeObserver", class {
      observe() {}
      unobserve() {}
      disconnect() {}
    });
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url === "/api/auth/me") {
        return new Response(
          JSON.stringify({
            user: { id: 1, username: "alice", role: "operator" },
            expires_at: new Date(Date.now() + 3_600_000).toISOString(),
          }),
        );
      }
      if (url.startsWith("/api/auth/")) {
        return new Response(JSON.stringify({ token: makeToken(claims()), expires_at: "" }));
      }
      return new Response(
        JSON.stringify(
          url.includes("/retention") ? { data: { default_days: 30, plcs: [] } } : { data: [] },
        ),
      );
    }));
    render(
      <MemoryRouter initialEntries={[{ pathname: "/login", state: { from: "/historian" } }]}>
        <AuthProvider>
          <QueryClientProvider client={new QueryClient()}>
            <App />
          </QueryClientProvider>
        </AuthProvider>
      </MemoryRouter>,
    );

    expect(await screen.findByRole("heading", { name: "Historian" })).toBeInTheDocument();
  });
});
