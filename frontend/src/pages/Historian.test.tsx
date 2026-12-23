import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Historian, toChart } from "@/pages/Historian";

vi.mock("@/contexts/auth", () => ({
  useAuth: () => ({ getWsToken: () => "tok" }),
}));

const sample = (plc_name: string, sec: number, value: string) => ({
  plc_name,
  tag: "Temp",
  timestamp: new Date(sec * 1000).toISOString(),
  value,
  quality: "good",
});

describe("toChart", () => {
  it("keeps one series per PLC and skips values that are not numbers", () => {
    const { points, plcs } = toChart([
      sample("b", 1, "10"),
      sample("a", 1, "1"),
      sample("a", 2, "text"),
      sample("a", 3, "2"),
    ]);
    expect(plcs).toEqual(["a", "b"]);
    expect(points).toEqual([
      { t: 1000, values: { a: 1, b: 10 } },
      { t: 3000, values: { a: 2 } },
    ]);
  });

  it("keeps two samples of one PLC with the same timestamp", () => {
    expect(toChart([sample("a", 1, "1"), sample("a", 1, "2")]).points).toHaveLength(2);
  });
});

describe("Historian", () => {
  const fetchMock = vi.fn();

  beforeEach(() => {
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal(
      "ResizeObserver",
      class {
        observe() {}
        unobserve() {}
        disconnect() {}
      },
    );
  });
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("queries with only a tag and says when the limit cut the result", async () => {
    fetchMock.mockImplementation(async (url: string) =>
      new Response(
        JSON.stringify(
          url.includes("/retention")
            ? { data: { default_days: 30, plcs: [] } }
            : {
                data: [sample("a", 1, "1"), sample("b", 2, "2")],
                pagination: { limit: 2, offset: 0, count: 2 },
              },
        ),
      ),
    );
    render(
      <QueryClientProvider client={new QueryClient()}>
        <Historian />
      </QueryClientProvider>,
    );
    await userEvent.type(screen.getByLabelText("Tag *"), "Temp");
    await userEvent.click(screen.getByRole("button", { name: "Run query" }));

    expect(
      await screen.findByText("2 samples (limit reached: the newest in the range)"),
    ).toBeInTheDocument();
    const url = fetchMock.mock.calls.map(([u]) => String(u)).find((u) => u.includes("/query?"));
    expect(url).toBe("/api/historian/query?tag=Temp&limit=100");
  });
});
