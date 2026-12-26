import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Audit } from "@/pages/Audit";
import { routes } from "@/router";

vi.mock("@/contexts/auth", () => ({
  useAuth: () => ({ getWsToken: () => "tok", user: { id: 1, username: "root", role: "admin" } }),
}));

const event = {
  timestamp: "2026-01-01T10:00:00Z",
  action: "tag.write",
  username: "bob",
  detail: "plc=a tag=b outcome=failed",
  ip: "10.0.0.9:1",
};
const page = (data: unknown[], offset = 0, has_more = false) =>
  new Response(JSON.stringify({ data, pagination: { limit: 100, offset, has_more } }));

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn(async (path: string) => {
    const offset = Number(new URLSearchParams(path.split("?")[1]).get("offset"));
    return page([event], offset, offset === 0);
  });
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function renderPage() {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Audit />
    </QueryClientProvider>,
  );
}

const lastParams = () => new URLSearchParams(String(fetchMock.mock.lastCall?.[0]).split("?")[1]);

describe("Audit", () => {
  it("is an admin page", () => {
    expect(routes.find((r) => r.path === "/audit")).toMatchObject({ label: "Audit log", requiredRole: "admin" });
  });

  it("lists events and pages with Previous and Next", async () => {
    renderPage();
    expect(screen.getByText("Loading…")).toBeInTheDocument();
    expect(await screen.findByRole("cell", { name: "bob" })).toBeInTheDocument();
    expect(screen.getByRole("cell", { name: event.detail })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Previous" })).toBeDisabled();

    await userEvent.click(screen.getByRole("button", { name: "Next" }));
    await waitFor(() => expect(lastParams().get("offset")).toBe("100"));
    await waitFor(() => expect(screen.getByRole("button", { name: "Next" })).toBeDisabled());

    await userEvent.click(screen.getByRole("button", { name: "Previous" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Previous" })).toBeDisabled());
  });

  it("applies the filters on submit, from the first page", async () => {
    renderPage();
    await userEvent.click(await screen.findByRole("button", { name: "Next" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));

    fireEvent.change(screen.getByLabelText("From"), { target: { value: "2026-01-01T00:00" } });
    fireEvent.change(screen.getByLabelText("To"), { target: { value: "2026-01-02T00:00" } });
    await userEvent.type(screen.getByLabelText("User"), "bob");
    await userEvent.type(screen.getByLabelText("Action"), "tag.write");
    expect(fetchMock).toHaveBeenCalledTimes(2);

    await userEvent.click(screen.getByRole("button", { name: "Apply" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(3));
    expect(Object.fromEntries(lastParams())).toEqual({
      from: new Date("2026-01-01T00:00").toISOString(),
      // The whole minute of "to" is included.
      to: new Date("2026-01-02T00:00:59.999").toISOString(),
      username: "bob",
      action: "tag.write",
      limit: "100",
      offset: "0",
    });
  });

  it("rejects a range that ends before it starts", async () => {
    renderPage();
    await screen.findByRole("cell", { name: "bob" });
    fireEvent.change(screen.getByLabelText("From"), { target: { value: "2026-01-02T00:00" } });
    fireEvent.change(screen.getByLabelText("To"), { target: { value: "2026-01-01T00:00" } });
    await userEvent.click(screen.getByRole("button", { name: "Apply" }));
    expect(screen.getByRole("alert")).toHaveTextContent('"To" is earlier than "From".');
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("says when nothing matches", async () => {
    fetchMock.mockImplementation(async () => page([]));
    renderPage();
    expect(await screen.findByText("No events match.")).toBeInTheDocument();
  });

  it("shows the error of a failed query", async () => {
    fetchMock.mockImplementation(
      async () => new Response(JSON.stringify({ error: { code: "internal_error", message: "audit query failed" } }), { status: 500 }),
    );
    renderPage();
    expect(await screen.findByRole("alert")).toHaveTextContent("audit query failed");
  });
});
