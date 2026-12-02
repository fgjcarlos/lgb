export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

// A 401 from the auth endpoints is an expected outcome (wrong credentials,
// already-ended session), so it must not re-enter the global logout hook.
// Doing so looped POST /api/auth/logout forever (#154).
const AUTH_EXEMPT_PATHS = new Set(["/api/auth/login", "/api/auth/logout"]);

type LogoutFn = () => void;
let onUnauthorized: LogoutFn | null = null;

export function setAuthLogout(fn: LogoutFn | null) {
  onUnauthorized = fn;
}

interface ApiFetchOptions extends Omit<RequestInit, "body"> {
  body?: BodyInit | null;
}

export async function apiFetch<T>(
  path: string,
  options: ApiFetchOptions = {},
): Promise<T> {
  const { headers, body, ...rest } = options;
  const mergedHeaders = new Headers(headers);
  if (!mergedHeaders.has("Content-Type") && body) {
    mergedHeaders.set("Content-Type", "application/json");
  }
  // The browser sends the HttpOnly session cookie on same-origin XHR.
  // We make the intent explicit here so future maintainers do not add
  // a header-based fallback that would re-introduce the localStorage
  // token we are explicitly avoiding (Fix for #78).
  const resp = await fetch(path, {
    ...rest,
    body,
    credentials: "same-origin",
    headers: mergedHeaders,
  });

  if (resp.status === 401) {
    const err = await parseApiError(resp, "unauthorized", "session expired");
    if (!AUTH_EXEMPT_PATHS.has(path)) {
      onUnauthorized?.();
    }
    throw err;
  }

  if (!resp.ok) {
    throw await parseApiError(
      resp,
      "request_failed",
      `request failed with status ${resp.status}`,
    );
  }

  if (resp.status === 204) {
    return undefined as T;
  }
  return (await resp.json()) as T;
}

async function parseApiError(
  resp: Response,
  fallbackCode: string,
  fallbackMessage: string,
): Promise<ApiError> {
  let code = fallbackCode;
  let message = fallbackMessage;
  try {
    const body = (await resp.json()) as { error?: { code: string; message: string } };
    if (body.error) {
      code = body.error.code;
      message = body.error.message;
    }
  } catch {
    // swallow parse errors; fall back to defaults
  }
  return new ApiError(resp.status, code, message);
}
