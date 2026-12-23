import { useState } from "react";
import { useForm } from "react-hook-form";
import { zodResolver } from "@hookform/resolvers/zod";
import { z } from "zod";
import {
  CartesianGrid,
  Legend,
  Line,
  LineChart,
  ResponsiveContainer,
  Tooltip,
  XAxis,
  YAxis,
} from "recharts";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { UnavailableBanner } from "@/components/UnavailableBanner";
import {
  useHistorianQuery,
  useHistorianRetention,
  type HistorianQueryParams,
  type HistorianSample,
} from "@/hooks/useApi";
import { ApiError } from "@/lib/api";

const querySchema = z.object({
  plc: z.string().optional(),
  tag: z.string().min(1, "Tag is required"),
  from: z.string().optional(),
  to: z.string().optional(),
  limit: z.coerce.number().int().min(1).max(1000).optional(),
});

type QueryFormValues = z.infer<typeof querySchema>;

function toNumeric(value: unknown): number | null {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (typeof value === "boolean") return value ? 1 : 0;
  if (typeof value === "string") {
    const n = Number(value);
    return Number.isFinite(n) ? n : null;
  }
  return null;
}

// datetime-local inputs carry no zone: they are read as browser-local time.
const LOCAL_TZ = Intl.DateTimeFormat().resolvedOptions().timeZone;

function toIsoOrUndef(local: string | undefined): string | undefined {
  if (!local) return undefined;
  const d = new Date(local);
  if (Number.isNaN(d.getTime())) return undefined;
  return d.toISOString();
}

// One line per PLC, up to the number of --chart-N colours in index.css.
const MAX_CHART_PLCS = 8;

interface ChartPoint {
  t: number;
  values: Record<string, number>;
}

// Groups numeric samples (already in time order) into one point per timestamp.
export function toChart(rows: HistorianSample[]) {
  const points: ChartPoint[] = [];
  const plcs = new Set<string>();
  for (const row of rows) {
    const value = toNumeric(row.value);
    if (value === null) continue;
    plcs.add(row.plc_name);
    const t = new Date(row.timestamp).getTime();
    let point = points[points.length - 1];
    if (!point || point.t !== t || row.plc_name in point.values) {
      point = { t, values: {} };
      points.push(point);
    }
    point.values[row.plc_name] = value;
  }
  return { points, plcs: [...plcs].sort() };
}

export function Historian() {
  const [params, setParams] = useState<HistorianQueryParams | null>(null);

  const {
    register,
    handleSubmit,
    formState: { errors },
  } = useForm<QueryFormValues>({
    resolver: zodResolver(querySchema),
    defaultValues: { plc: "", tag: "", from: "", to: "", limit: 100 },
  });

  const query = useHistorianQuery(params);
  const retention = useHistorianRetention();

  const onSubmit = handleSubmit((values) => {
    setParams({
      plc: values.plc || undefined,
      tag: values.tag,
      from: toIsoOrUndef(values.from),
      to: toIsoOrUndef(values.to),
      limit: values.limit,
    });
  });

  const endpointUnavailable =
    query.error instanceof ApiError && query.error.status === 503;

  const samples = query.data?.data ?? [];
  const chart = toChart(samples);
  const limitReached =
    query.data !== undefined && samples.length >= query.data.pagination.limit;

  return (
    <div className="space-y-6">
      <header>
        <h1 className="text-2xl font-semibold">Historian</h1>
        <p className="text-sm text-muted-foreground">
          Query stored PLC tag samples over a time range.
        </p>
      </header>

      <Card>
        <CardHeader>
          <CardTitle>Query</CardTitle>
          <CardDescription>
            Tag is required. A blank PLC means every PLC, and blank from / to
            mean all-time. Without a from date, the newest samples are shown
            when there are more than the limit. Dates are in your browser&apos;s time zone ({LOCAL_TZ}); they are sent to the
            gateway as UTC.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <form
            className="grid gap-4 md:grid-cols-2 lg:grid-cols-5"
            onSubmit={onSubmit}
          >
            <div className="space-y-2">
              <Label htmlFor="plc">PLC</Label>
              <Input id="plc" placeholder="all" {...register("plc")} />
            </div>
            <div className="space-y-2">
              <Label htmlFor="tag">Tag *</Label>
              <Input id="tag" {...register("tag")} />
              {errors.tag && (
                <p className="text-xs text-destructive">{errors.tag.message}</p>
              )}
            </div>
            <div className="space-y-2">
              <Label htmlFor="from">From ({LOCAL_TZ})</Label>
              <Input
                id="from"
                type="datetime-local"
                {...register("from")}
              />
            </div>
            <div className="space-y-2">
              <Label htmlFor="to">To ({LOCAL_TZ})</Label>
              <Input id="to" type="datetime-local" {...register("to")} />
            </div>
            <div className="space-y-2">
              <Label htmlFor="limit">Limit</Label>
              <Input
                id="limit"
                type="number"
                min={1}
                max={1000}
                {...register("limit")}
              />
              {errors.limit && (
                <p className="text-xs text-destructive">{errors.limit.message}</p>
              )}
            </div>
            <div className="md:col-span-2 lg:col-span-5">
              <Button type="submit" disabled={query.isFetching}>
                {query.isFetching ? "Querying…" : "Run query"}
              </Button>
            </div>
          </form>
        </CardContent>
      </Card>

      {endpointUnavailable && (
        <UnavailableBanner message="Historian store is not configured on this gateway. Enable it in the YAML config and restart the service." />
      )}

      {params && !endpointUnavailable && (
        <Card>
          <CardHeader>
            <CardTitle>Results</CardTitle>
            <CardDescription>
              {query.data
                ? `${samples.length} sample${samples.length === 1 ? "" : "s"}${
                    limitReached
                      ? ` (limit reached: the ${params.from ? "oldest" : "newest"} in the range)`
                      : ""
                  }`
                : "Running…"}
            </CardDescription>
          </CardHeader>
          <CardContent className="space-y-4">
            {query.isLoading ? (
              <p className="text-sm text-muted-foreground">Loading…</p>
            ) : query.isError ? (
              <p className="text-sm text-destructive">
                {query.error.message}
              </p>
            ) : !query.data || query.data.data.length === 0 ? (
              <p className="text-sm text-muted-foreground">
                No historical data for the selected range.
              </p>
            ) : (
              <>
                {chart.points.length > 0 && (
                  <div className="h-64">
                    <ResponsiveContainer width="100%" height="100%">
                      <LineChart data={chart.points}>
                        <CartesianGrid strokeDasharray="3 3" />
                        <XAxis
                          dataKey="t"
                          type="number"
                          domain={["dataMin", "dataMax"]}
                          tickFormatter={(t) =>
                            new Date(t).toLocaleString()
                          }
                        />
                        <YAxis allowDecimals />
                        <Tooltip
                          labelFormatter={(t) =>
                            new Date(t).toLocaleString()
                          }
                          formatter={(v, name) => [String(v), name]}
                        />
                        {chart.plcs.length > 1 && (
                          <Legend
                            formatter={(name) => (
                              <span className="text-foreground">{name}</span>
                            )}
                          />
                        )}
                        {chart.plcs.slice(0, MAX_CHART_PLCS).map((plc, i) => (
                          <Line
                            key={plc}
                            type="monotone"
                            name={plc}
                            dataKey={(p: ChartPoint) => p.values[plc]}
                            stroke={`var(--chart-${i + 1})`}
                            strokeWidth={2}
                            dot={false}
                            connectNulls
                            isAnimationActive={false}
                          />
                        ))}
                      </LineChart>
                    </ResponsiveContainer>
                  </div>
                )}
                {chart.plcs.length > MAX_CHART_PLCS && (
                  <p className="text-sm text-muted-foreground">
                    The chart shows the first {MAX_CHART_PLCS} of{" "}
                    {chart.plcs.length} PLCs. Enter a PLC to chart another one;
                    the table has them all.
                  </p>
                )}
                <Table>
                  <TableHeader>
                    <TableRow>
                      <TableHead>PLC</TableHead>
                      <TableHead>Tag</TableHead>
                      <TableHead>Value</TableHead>
                      <TableHead>Quality</TableHead>
                      <TableHead>Timestamp</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {query.data.data.map((row, i) => (
                      <TableRow key={`${row.plc_name}:${row.tag}:${i}`}>
                        <TableCell>{row.plc_name}</TableCell>
                        <TableCell className="font-mono text-xs">
                          {row.tag}
                        </TableCell>
                        <TableCell>{String(row.value)}</TableCell>
                        <TableCell>{row.quality}</TableCell>
                        <TableCell className="text-xs text-muted-foreground">
                          {new Date(row.timestamp).toLocaleString()}
                        </TableCell>
                      </TableRow>
                    ))}
                  </TableBody>
                </Table>
              </>
            )}
          </CardContent>
        </Card>
      )}

      {retention.data && (
        <Card>
          <CardHeader>
            <CardTitle>Retention</CardTitle>
            <CardDescription>
              Effective retention per tag: a tag override beats its PLC
              default, which beats the global default of{" "}
              {retention.data.data.default_days} days. Edit overrides on the
              PLCs page.
            </CardDescription>
          </CardHeader>
          <CardContent>
            {retention.data.data.plcs.length === 0 ? (
              <p className="text-sm text-muted-foreground">
                No PLCs configured.
              </p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>PLC</TableHead>
                    <TableHead>Tag</TableHead>
                    <TableHead>Retention (days)</TableHead>
                    <TableHead>Set by</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {retention.data.data.plcs.flatMap((plc) => [
                    <TableRow key={plc.name}>
                      <TableCell className="font-medium">{plc.name}</TableCell>
                      <TableCell className="text-muted-foreground">
                        PLC default
                      </TableCell>
                      <TableCell>{plc.retention_days}</TableCell>
                      <TableCell>{plc.source}</TableCell>
                    </TableRow>,
                    ...plc.tags.map((tag) => (
                      <TableRow key={`${plc.name}:${tag.name}`}>
                        <TableCell />
                        <TableCell className="font-mono text-xs">
                          {tag.name}
                        </TableCell>
                        <TableCell>{tag.retention_days}</TableCell>
                        <TableCell>{tag.source}</TableCell>
                      </TableRow>
                    )),
                  ])}
                </TableBody>
              </Table>
            )}
          </CardContent>
        </Card>
      )}
    </div>
  );
}
