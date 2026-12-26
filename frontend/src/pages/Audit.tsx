import { useState } from "react";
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
import { useAuditEvents, type AuditFilters } from "@/hooks/useApi";
import { ApiError } from "@/lib/api";

const PAGE_SIZE = 100;

export function Audit() {
  const [filters, setFilters] = useState<AuditFilters>({});
  const [offset, setOffset] = useState(0);
  const [rangeError, setRangeError] = useState<string | null>(null);
  const query = useAuditEvents(filters, { limit: PAGE_SIZE, offset });
  const events = query.data?.data ?? [];

  const unavailable =
    query.error instanceof ApiError &&
    (query.error.status === 404 || query.error.status === 503);

  function onSubmit(e: React.FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = new FormData(e.currentTarget);
    const field = (name: string) => String(form.get(name) ?? "");
    const from = field("from") ? new Date(field("from")) : null;
    // The whole minute of "to" is included: the input has no seconds.
    const to = field("to") ? new Date(new Date(field("to")).getTime() + 59_999) : null;
    if (from && to && to < from) {
      setRangeError('"To" is earlier than "From".');
      return;
    }
    setRangeError(null);
    setOffset(0);
    setFilters({
      from: from?.toISOString(),
      to: to?.toISOString(),
      username: field("username"),
      action: field("action"),
    });
  }

  return (
    <div className="space-y-6">
      <header>
        <h1 className="text-2xl font-semibold">Audit log</h1>
        <p className="text-sm text-muted-foreground">
          Sign-ins, changes and tag writes, newest first. Admin only.
        </p>
      </header>

      {unavailable && (
        <UnavailableBanner message="The audit log is not available on this gateway." />
      )}

      <Card>
        <CardHeader>
          <CardTitle>Filters</CardTitle>
          <CardDescription>User and action must match exactly.</CardDescription>
        </CardHeader>
        <CardContent>
          <form className="grid gap-4 md:grid-cols-[1fr_1fr_1fr_1fr_auto]" onSubmit={onSubmit}>
            <div className="space-y-2">
              <Label htmlFor="from">From</Label>
              <Input id="from" name="from" type="datetime-local" />
            </div>
            <div className="space-y-2">
              <Label htmlFor="to">To</Label>
              <Input id="to" name="to" type="datetime-local" />
            </div>
            <div className="space-y-2">
              <Label htmlFor="username">User</Label>
              <Input id="username" name="username" autoComplete="off" />
            </div>
            <div className="space-y-2">
              <Label htmlFor="action">Action</Label>
              <Input id="action" name="action" autoComplete="off" placeholder="tag.write" />
            </div>
            <div className="self-end">
              <Button type="submit">Apply</Button>
            </div>
            {rangeError && (
              <p role="alert" className="text-sm text-destructive md:col-span-5">
                {rangeError}
              </p>
            )}
          </form>
        </CardContent>
      </Card>

      <Card>
        <CardHeader>
          <CardTitle>Events</CardTitle>
        </CardHeader>
        <CardContent>
          {query.isLoading ? (
            <p className="text-sm text-muted-foreground">Loading…</p>
          ) : query.isError ? (
            !unavailable && (
              <p role="alert" className="text-sm text-destructive">
                {query.error.message}
              </p>
            )
          ) : events.length === 0 ? (
            <p className="text-sm text-muted-foreground">No events match.</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>Time</TableHead>
                  <TableHead>User</TableHead>
                  <TableHead>Action</TableHead>
                  <TableHead>Detail</TableHead>
                  <TableHead>Address</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {events.map((event, i) => (
                  <TableRow key={`${event.timestamp}-${i}`}>
                    <TableCell className="whitespace-nowrap text-xs">
                      {new Date(event.timestamp).toLocaleString()}
                    </TableCell>
                    <TableCell>{event.username}</TableCell>
                    <TableCell>{event.action}</TableCell>
                    <TableCell className="break-all text-xs">{event.detail}</TableCell>
                    <TableCell className="text-xs text-muted-foreground">{event.ip}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
          <div className="mt-4 flex justify-between">
            <Button
              variant="outline"
              size="sm"
              disabled={offset === 0}
              onClick={() => setOffset((o) => Math.max(0, o - PAGE_SIZE))}
            >
              Previous
            </Button>
            <Button
              variant="outline"
              size="sm"
              disabled={!query.data?.pagination.has_more}
              onClick={() => setOffset((o) => o + PAGE_SIZE)}
            >
              Next
            </Button>
          </div>
        </CardContent>
      </Card>
    </div>
  );
}
