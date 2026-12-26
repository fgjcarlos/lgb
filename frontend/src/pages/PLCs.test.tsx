import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { PLCs } from "@/pages/PLCs";

vi.mock("@/contexts/auth", () => ({
  useAuth: () => ({ getWsToken: () => "tok" }),
}));

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const tag = (name: string) => ({
  name,
  type: "Float",
  writable: true,
  dcmd_enabled: false,
  opcua_write_enabled: false,
  deadband: { absolute: 0, percent: 0 },
  retention_days: 0,
});

let fetchMock: ReturnType<typeof vi.fn>;
let rulesStatus: number;

beforeEach(() => {
  rulesStatus = 200;
  fetchMock = vi.fn(async (path: string) => {
    if (path === "/api/acl/rules") {
      return rulesStatus === 200
        ? json({ data: [{ id: 1, role: "operator", plc: "p1", tag: "ruled", allow_write: true, stale: false }] })
        : json({ error: { code: "internal", message: "nope" } }, rulesStatus);
    }
    return json({
      data: [{ name: "p1", address: "10.0.0.1", slot: 0, socket_timeout: "", scan_rate: "", path: "", retention_days: 0, tags: [tag("ruled"), tag("free")] }],
    });
  });
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

const puts = () => fetchMock.mock.calls.filter(([, i]) => i?.method === "PUT");

async function editPLC() {
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <MemoryRouter>
        <PLCs />
      </MemoryRouter>
    </QueryClientProvider>,
  );
  await userEvent.click(await screen.findByRole("button", { name: "Edit p1" }));
  await waitFor(() => expect(fetchMock.mock.calls.some(([p]) => p === "/api/acl/rules")).toBe(true));
}

const save = () => userEvent.click(screen.getByRole("button", { name: "Save changes" }));

describe("PLCs: removing tags that have write rules", () => {
  it("asks for confirmation naming the removed or renamed tag", async () => {
    await editPLC();
    const name = screen.getByDisplayValue("ruled");
    await userEvent.clear(name);
    await userEvent.type(name, "renamed");
    await save();

    expect(await screen.findByRole("alertdialog")).toHaveTextContent("ruled");
    expect(screen.getByRole("alertdialog")).not.toHaveTextContent("free");
    await userEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(puts()).toHaveLength(0);

    await save();
    await userEvent.click(await screen.findByRole("button", { name: "Save and keep rules" }));

    await waitFor(() => expect(puts()).toHaveLength(1));
    expect(JSON.parse(puts()[0]![1].body).tags.map((t: { name: string }) => t.name)).toEqual(["renamed", "free"]);
  });

  it("saves directly when the removed tag has no rules", async () => {
    await editPLC();
    await userEvent.click(screen.getByRole("button", { name: "Remove tag 2" }));
    await save();

    await waitFor(() => expect(puts()).toHaveLength(1));
  });

  it("does not block saving when the rules failed to load", async () => {
    rulesStatus = 500;
    await editPLC();
    await userEvent.click(screen.getByRole("button", { name: "Remove tag 1" }));
    await save();

    await waitFor(() => expect(puts()).toHaveLength(1));
  });
});
