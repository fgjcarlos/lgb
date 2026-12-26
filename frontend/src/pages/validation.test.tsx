import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ReactElement } from "react";
import { MemoryRouter } from "react-router-dom";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Historian } from "@/pages/Historian";
import { Login } from "@/pages/Login";
import { PLCs } from "@/pages/PLCs";
import { Users } from "@/pages/Users";

vi.mock("@/contexts/auth", () => ({
  useAuth: () => ({
    isAuthenticated: false,
    login: vi.fn(),
    logout: vi.fn(),
    getWsToken: () => "tok",
    user: { id: 1, username: "root", role: "admin" },
  }),
}));

let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  fetchMock = vi.fn(async (url: string) =>
    new Response(
      JSON.stringify(
        url.includes("/retention")
          ? { data: { default_days: 30, plcs: [] } }
          : { data: [], pagination: { limit: 100, offset: 0, count: 0 } },
      ),
    ),
  );
  vi.stubGlobal("fetch", fetchMock);
});

afterEach(() => {
  vi.unstubAllGlobals();
});

function renderPage(page: ReactElement) {
  render(
    <QueryClientProvider client={new QueryClient()}>
      <MemoryRouter>{page}</MemoryRouter>
    </QueryClientProvider>,
  );
}

const set = (label: string, value: string) =>
  fireEvent.change(screen.getByLabelText(label), { target: { value } });

// fireEvent.submit skips native min/max/step validation, so the schema answers.
const submit = (button: string) =>
  fireEvent.submit(screen.getByRole("button", { name: button }).closest("form")!);

const sent = () => fetchMock.mock.calls.filter(([, i]) => i?.method === "POST");

describe("form validation messages", () => {
  it("Login requires both fields", async () => {
    renderPage(<Login />);
    submit("Sign in");
    expect(await screen.findByText("Username is required")).toBeInTheDocument();
    expect(screen.getByText("Password is required")).toBeInTheDocument();
  });

  it("Historian requires a tag and bounds the limit", async () => {
    renderPage(<Historian />);
    submit("Run query");
    expect(await screen.findByText("Tag is required")).toBeInTheDocument();
    for (const [value, message] of [
      ["0", "Number must be greater than or equal to 1"],
      ["", "Number must be greater than or equal to 1"],
      ["1001", "Number must be less than or equal to 1000"],
      ["100000000000000000000", "Number must be less than or equal to 1000"],
      ["1.5", "Expected integer, received float"],
    ]) {
      set("Limit", value);
      submit("Run query");
      expect(await screen.findByText(message)).toBeInTheDocument();
    }
  });

  it("Users requires a username and a long enough password", async () => {
    renderPage(<Users />);
    submit("Create");
    expect(await screen.findByText("Username is required")).toBeInTheDocument();
    expect(screen.getByText("Password must be at least 12 characters")).toBeInTheDocument();
    set("Password", "é".repeat(37));
    submit("Create");
    expect(await screen.findByText("Password must be at most 72 bytes")).toBeInTheDocument();
    expect(sent()).toHaveLength(0);
  });

  it("PLCs reports each invalid field and sends nothing", async () => {
    renderPage(<PLCs />);
    await userEvent.click(screen.getByRole("button", { name: "Add PLC" }));
    await userEvent.click(screen.getByRole("button", { name: /add tag/i }));
    submit("Create PLC");
    expect(await screen.findByText("Name is required")).toBeInTheDocument();
    expect(screen.getByText("Address is required")).toBeInTheDocument();
    expect(screen.getByText("Tag name required")).toBeInTheDocument();

    for (const [label, value, message] of [
      ["Slot (0–15)", "16", "0–15"],
      ["Slot (0–15)", "1.5", "Expected integer, received float"],
      ["Scan rate", "soon", "Must be a Go duration (e.g. 500ms, 1s, 2m)"],
      ["Deadband % for tag 1", "101", "Must be ≤ 100"],
      ["Deadband abs for tag 1", "-1", "Must be ≥ 0"],
    ]) {
      set(label, value);
      submit("Create PLC");
      expect(await screen.findByText(message, { selector: "p" })).toBeInTheDocument();
    }

    set("Deadband abs for tag 1", "");
    set("Deadband % for tag 1", "");
    for (const [value, message] of [
      ["1.5", "Whole days"],
      ["-1", "Must be ≥ 0"],
      ["36501", "Must be ≤ 36500"],
    ]) {
      set("Historian retention days for tag 1", value);
      submit("Create PLC");
      expect(await screen.findByText(message, { selector: "p" })).toBeInTheDocument();
    }
    expect(sent()).toHaveLength(0);
  });

  it("PLCs sends numbers, with empty fields as zero", async () => {
    renderPage(<PLCs />);
    await userEvent.click(screen.getByRole("button", { name: "Add PLC" }));
    await userEvent.click(screen.getByRole("button", { name: /add tag/i }));
    set("Name", "p1");
    set("Address", "10.0.0.1");
    set("Slot (0–15)", "2");
    fireEvent.change(screen.getByPlaceholderText("Motor.Speed"), { target: { value: "T" } });
    submit("Create PLC");
    await waitFor(() => expect(sent()).toHaveLength(1));
    expect(JSON.parse(sent()[0][1].body)).toMatchObject({
      slot: 2,
      retention_days: 0,
      tags: [{ name: "T", deadband: { absolute: 0, percent: 0 }, retention_days: 0 }],
    });
  });
});
