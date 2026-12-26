import {
  useMutation,
  useQuery,
  useQueryClient,
  type UseMutationResult,
  type UseQueryResult,
} from "@tanstack/react-query";
import { apiFetch, ApiError } from "@/lib/api";
import { useAuth } from "@/contexts/auth";

export interface PaginationEnvelope {
  limit: number;
  offset: number;
  count: number;
}

export interface PagedResponse<T> {
  data: T[];
  pagination: PaginationEnvelope;
}

export interface TagRow {
  plc: string;
  tag: string;
  value: number | string | boolean | null;
  quality: string;
  timestamp: string;
}

export function useCurrentTags(
  params: { limit?: number; offset?: number } = {},
): UseQueryResult<PagedResponse<TagRow>, ApiError | Error> {
  const { getWsToken } = useAuth();
  const limit = params.limit ?? 100;
  const offset = params.offset ?? 0;
  return useQuery({
    queryKey: ["tags", "current", limit, offset],
    queryFn: () =>
      apiFetch<PagedResponse<TagRow>>(
        `/api/tags/current?limit=${limit}&offset=${offset}`,
        {},
      ),
    enabled: !!getWsToken,
    refetchInterval: 10_000,
  });
}

const CURRENT_TAGS_PAGE = 1000; // server maximum for `limit`

/**
 * Every current tag value, paging through GET /api/tags/current
 * (`pagination.count` is the total), so no tag is cut off by the page limit.
 */
export function useAllCurrentTags(): UseQueryResult<TagRow[], ApiError | Error> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["tags", "current", "all"],
    queryFn: async () => {
      const rows: TagRow[] = [];
      for (let offset = 0; ; offset += CURRENT_TAGS_PAGE) {
        const page = await apiFetch<PagedResponse<TagRow>>(
          `/api/tags/current?limit=${CURRENT_TAGS_PAGE}&offset=${offset}`,
          {},
        );
        rows.push(...page.data);
        if (page.data.length === 0 || offset + CURRENT_TAGS_PAGE >= page.pagination.count) {
          return rows;
        }
      }
    },
    enabled: !!getWsToken,
    refetchInterval: 10_000,
  });
}

export interface MappingTag {
  name: string;
  type: string;
}

export interface Mapping {
  plc: string;
  address: string;
  scan_rate: string;
  tags: MappingTag[];
}

export function useMappings(): UseQueryResult<
  { data: Mapping[] },
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["config", "mappings"],
    queryFn: () =>
      apiFetch<{ data: Mapping[] }>("/api/config/mappings", {}),
    enabled: !!getWsToken,
  });
}

// ─── Stub hooks: filled in by PRs 4 and 5 ──────────────────────────────────

export interface HistorianSample {
  plc_name: string;
  tag: string;
  timestamp: string;
  value: number | string | boolean | null;
  quality: string;
}

export interface HistorianQueryParams {
  plc?: string;
  tag: string;
  from?: string;
  to?: string;
  limit?: number;
}

export function useHistorianQuery(
  params: HistorianQueryParams | null,
): UseQueryResult<PagedResponse<HistorianSample>, ApiError | Error> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["historian", params],
    queryFn: () => {
      if (!params) throw new Error("no query params");
      const search = new URLSearchParams();
      if (params.plc) search.set("plc", params.plc);
      search.set("tag", params.tag);
      if (params.from) search.set("from", params.from);
      if (params.to) search.set("to", params.to);
      if (params.limit) search.set("limit", String(params.limit));
      return apiFetch<PagedResponse<HistorianSample>>(
        `/api/historian/query?${search.toString()}`,
        {},
      );
    },
    enabled: !!getWsToken && !!params,
  });
}

// Effective historian retention per PLC and tag (#85).
export type RetentionSource = "tag" | "plc" | "global";

export interface HistorianRetention {
  default_days: number;
  plcs: {
    name: string;
    retention_days: number;
    source: RetentionSource;
    tags: { name: string; retention_days: number; source: RetentionSource }[];
  }[];
}

export function useHistorianRetention(): UseQueryResult<
  { data: HistorianRetention },
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["historian", "retention"],
    queryFn: () =>
      apiFetch<{ data: HistorianRetention }>("/api/historian/retention", {}),
    enabled: !!getWsToken,
    retry: false,
  });
}

export interface UserRow {
  id: number;
  username: string;
  role: "admin" | "operator" | "viewer";
  created_at: string;
}

export function useUsers(
  params: { limit?: number; offset?: number } = {},
): UseQueryResult<PagedResponse<UserRow>, ApiError | Error> {
  const { getWsToken } = useAuth();
  const limit = params.limit ?? 100;
  const offset = params.offset ?? 0;
  return useQuery({
    queryKey: ["users", limit, offset],
    queryFn: () =>
      apiFetch<PagedResponse<UserRow>>(
        `/api/users?limit=${limit}&offset=${offset}`,
        {},
      ),
    enabled: !!getWsToken,
  });
}

export interface AuditEventRow {
  timestamp: string;
  action: string;
  username?: string;
  target_id?: number;
  detail?: string;
  ip?: string;
}

export interface AuditFilters {
  from?: string;
  to?: string;
  username?: string;
  action?: string;
}

export function useAuditEvents(
  filters: AuditFilters,
  page: { limit: number; offset: number },
): UseQueryResult<
  { data: AuditEventRow[]; pagination: { limit: number; offset: number; has_more: boolean } },
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["audit", filters, page],
    queryFn: () => {
      const search = new URLSearchParams();
      for (const [name, value] of Object.entries(filters)) {
        if (value) search.set(name, value);
      }
      search.set("limit", String(page.limit));
      search.set("offset", String(page.offset));
      return apiFetch(`/api/audit?${search.toString()}`, {});
    },
    enabled: !!getWsToken,
  });
}

export interface BackupRestoreStatus {
  status: "idle" | "running" | "succeeded" | "failed";
  snapshot_id?: string;
  destination?: string;
  finished_at?: string;
  error?: string;
}

export interface BackupStatusResponse {
  status: "idle" | "running" | "failed";
  last_run?: string | null;
  last_error?: string;
  restore?: BackupRestoreStatus;
}

export function useBackupStatus(
  enabled = true,
): UseQueryResult<BackupStatusResponse, ApiError | Error> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["backup", "status"],
    queryFn: () =>
      apiFetch<BackupStatusResponse>("/api/backup/status", {}),
    enabled: !!getWsToken && enabled,
  });
}

export interface DoctorCheck {
  name: string;
  status: "pass" | "warn" | "fail";
  message: string;
}

export interface DoctorResponse {
  checks: DoctorCheck[];
  overall: "pass" | "warn" | "fail";
}

export function useDoctorChecks(): UseQueryResult<
  DoctorResponse,
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["doctor"],
    queryFn: () => apiFetch<DoctorResponse>("/api/doctor", {}),
    enabled: !!getWsToken,
    refetchInterval: 10_000,
  });
}

// ─── PLC config CRUD (admin-managed; backed by the SQLite plc store) ───────

export interface PLCTag {
  name: string;
  type: string;
  writable: boolean;
  dcmd_enabled: boolean; // PCS-CFG-5.2 — per-tag DCMD opt-in
  opcua_write_enabled: boolean; // PCS-CFG-5.3 — per-tag OPC UA write opt-in (default false)
  deadband: { absolute: number; percent: number }; // change-on-value deadband (S2/S4; zeros = any change)
  retention_days: number; // historian retention override; 0 = inherit the PLC/global default (#85)
}

export interface PLCRow {
  name: string;
  address: string;
  slot: number;
  socket_timeout: string;
  scan_rate: string;
  path: string;
  tags: PLCTag[];
  retention_days: number; // historian retention default for its tags; 0 = inherit the global (#85)
}

export function usePLCs(): UseQueryResult<
  { data: PLCRow[] },
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["plcs"],
    queryFn: () => apiFetch<{ data: PLCRow[] }>("/api/plcs", {}),
    enabled: !!getWsToken,
  });
}

export function usePLC(
  name: string | null,
): UseQueryResult<{ data: PLCRow }, ApiError | Error> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["plcs", name],
    queryFn: () =>
      apiFetch<{ data: PLCRow }>(`/api/plcs/${encodeURIComponent(name!)}`, {
        
      }),
    enabled: !!getWsToken && !!name,
  });
}

export function useCreatePLC(): UseMutationResult<
  { data: PLCRow },
  ApiError | Error,
  PLCRow
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (plc: PLCRow) =>
      apiFetch<{ data: PLCRow }>("/api/plcs", {
        method: "POST",
        
        body: JSON.stringify(plc),
      }),
    onSuccess: () => {
      // A new PLC can make stale rules match again.
      queryClient.invalidateQueries({ queryKey: ["acl"] });
      return queryClient.invalidateQueries({ queryKey: ["plcs"] });
    },
  });
}

export function useUpdatePLC(): UseMutationResult<
  { data: PLCRow },
  ApiError | Error,
  { name: string; plc: PLCRow }
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ name, plc }: { name: string; plc: PLCRow }) =>
      apiFetch<{ data: PLCRow }>(`/api/plcs/${encodeURIComponent(name)}`, {
        method: "PUT",
        
        body: JSON.stringify(plc),
      }),
    onSuccess: () => {
      // Write rules follow the PLC when it is renamed or deleted.
      queryClient.invalidateQueries({ queryKey: ["acl"] });
      return queryClient.invalidateQueries({ queryKey: ["plcs"] });
    },
  });
}

export function useDeletePLC(): UseMutationResult<
  void,
  ApiError | Error,
  string
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (name: string) =>
      apiFetch<void>(`/api/plcs/${encodeURIComponent(name)}`, {
        method: "DELETE",
        
      }),
    onSuccess: () => {
      // Write rules follow the PLC when it is renamed or deleted.
      queryClient.invalidateQueries({ queryKey: ["acl"] });
      return queryClient.invalidateQueries({ queryKey: ["plcs"] });
    },
  });
}

// ─── Per-PLC operational status (viewer+; backed by the live PLC manager) ───

export type PLCConnectionState = "never_connected" | "connected" | "disconnected";
export type PLCScanHealth = "none" | "ok" | "stale";

export interface PLCStatus {
  name: string;
  state: PLCConnectionState;
  scan_rate: string;
  scan_health: PLCScanHealth;
  connected_since: string | null;
  last_scan: string | null;
  last_scan_duration_ms: number | null;
  scan_count: number;
  read_count: number;
  read_error_count: number;
  connect_error_count: number;
  write_count: number;
  write_error_count: number;
  last_error: string;
  last_error_at: string | null;
  scan_latency_avg_ms: number | null;
  scan_latency_max_ms: number | null;
  scan_latency_samples: number;
}

export function usePLCStatus(
  name: string | null | undefined,
): UseQueryResult<{ data: PLCStatus }, ApiError | Error> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["plcs", name, "status"],
    queryFn: () =>
      apiFetch<{ data: PLCStatus }>(
        `/api/plcs/${encodeURIComponent(name!)}/status`,
        {},
      ),
    enabled: !!getWsToken && !!name,
    // 404 (unknown PLC) and 503 (no status support) will not fix themselves:
    // neither retry nor keep polling them.
    refetchInterval: (query) =>
      isPermanentStatusError(query.state.error) ? false : 2_000,
    retry: (count, err) => !isPermanentStatusError(err) && count < 3,
  });
}

// Runtime diagnostics for every managed PLC (GET /api/diagnostics), polled.
export function usePLCDiagnostics(): UseQueryResult<
  { data: PLCStatus[] },
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["diagnostics"],
    queryFn: () => apiFetch<{ data: PLCStatus[] }>("/api/diagnostics", {}),
    enabled: !!getWsToken,
    refetchInterval: (query) =>
      isPermanentStatusError(query.state.error) ? false : 5_000,
    retry: (count, err) => !isPermanentStatusError(err) && count < 3,
  });
}

function isPermanentStatusError(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 404 || err.status === 503);
}

// ─── ACL CRUD hooks (admin-only; backed by the SQLite tag_acl store) ────────

export interface ACLRule {
  id: number;
  role: string;
  plc: string;
  tag: string;
  allow_write: boolean;
  stale: boolean; // its PLC or tag does not exist
}

export interface ACLRuleInput {
  role: string;
  plc: string;
  tag: string;
  allow_write: boolean;
}

export function useACLRules(): UseQueryResult<
  { data: ACLRule[] },
  ApiError | Error
> {
  const { getWsToken } = useAuth();
  return useQuery({
    queryKey: ["acl"],
    queryFn: () =>
      apiFetch<{ data: ACLRule[] }>("/api/acl/rules", {}),
    enabled: !!getWsToken,
  });
}

export function useCreateACLRule(): UseMutationResult<
  { data: ACLRule },
  ApiError | Error,
  ACLRuleInput
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (input: ACLRuleInput) =>
      apiFetch<{ data: ACLRule }>("/api/acl/rules", {
        method: "POST",
        
        body: JSON.stringify(input),
      }),
    // Re-read on failure too, so the matrix always shows what the server holds.
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["acl"] }),
  });
}

export function useUpdateACLRule(): UseMutationResult<
  { data: ACLRule },
  ApiError | Error,
  { id: number; input: ACLRuleInput }
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: ({ id, input }: { id: number; input: ACLRuleInput }) =>
      apiFetch<{ data: ACLRule }>(`/api/acl/rules/${id}`, {
        method: "PUT",
        
        body: JSON.stringify(input),
      }),
    // Re-read on failure too, so the matrix always shows what the server holds.
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["acl"] }),
  });
}

export function useDeleteACLRule(): UseMutationResult<
  void,
  ApiError | Error,
  number
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: (id: number) =>
      apiFetch<void>(`/api/acl/rules/${id}`, {
        method: "DELETE",
        
      }),
    // Re-read on failure too, so the matrix always shows what the server holds.
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["acl"] }),
  });
}

export function useDeleteStaleACLRules(): UseMutationResult<
  { data: { deleted: number } },
  ApiError | Error,
  void
> {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: () =>
      apiFetch<{ data: { deleted: number } }>("/api/acl/rules/stale", {
        method: "DELETE",
      }),
    onSettled: () => queryClient.invalidateQueries({ queryKey: ["acl"] }),
  });
}

// ─── Write tag mutation (HTTP write surface) ─────────────────────────────────

export function useWriteTag(
  plcName: string,
  tagName: string,
): UseMutationResult<void, ApiError | Error, { value: unknown }> {
  return useMutation({
    mutationFn: ({ value }: { value: unknown }) =>
      apiFetch<void>(
        `/api/plcs/${encodeURIComponent(plcName)}/tags/${encodeURIComponent(tagName)}/write`,
        {
          method: "POST",
          
          body: JSON.stringify({ value }),
        },
      ),
  });
}
