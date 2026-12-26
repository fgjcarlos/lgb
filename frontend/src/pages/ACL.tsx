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
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import {
  usePLCs,
  useACLRules,
  useCreateACLRule,
  useUpdateACLRule,
  useDeleteACLRule,
  useDeleteStaleACLRules,
  type ACLRule,
  type PLCTag,
} from "@/hooks/useApi";
import { ApiError } from "@/lib/api";

const ROLES = ["admin", "operator", "viewer"] as const;
type Role = (typeof ROLES)[number];

interface TagKey {
  plc: string;
  tag: PLCTag;
}

// Build a lookup map: "role|plc|tag" → ACLRule for fast cell resolution.
function buildRuleMap(rules: ACLRule[]): Map<string, ACLRule> {
  const map = new Map<string, ACLRule>();
  for (const r of rules) {
    map.set(`${r.role}|${r.plc}|${r.tag}`, r);
  }
  return map;
}

interface CellProps {
  role: Role;
  plc: string;
  tagName: string;
  rule: ACLRule | undefined;
}

function ACLCell({ role, plc, tagName, rule }: CellProps) {
  const createMutation = useCreateACLRule();
  const updateMutation = useUpdateACLRule();
  const deleteMutation = useDeleteACLRule();
  const [error, setError] = useState<string | null>(null);
  const callbacks = {
    onSuccess: () => setError(null),
    onError: (err: Error) => setError(err.message || "change failed"),
  };

  const isChecked = rule?.allow_write === true;
  const isPending =
    createMutation.isPending ||
    updateMutation.isPending ||
    deleteMutation.isPending;

  function handleChange(checked: boolean) {
    if (checked) {
      // unchecked → checked
      if (!rule) {
        // No rule exists — create with allow_write=true
        createMutation.mutate(
          { role, plc, tag: tagName, allow_write: true },
          callbacks,
        );
      } else {
        // Rule exists with allow_write=false — update to true
        updateMutation.mutate(
          { id: rule.id, input: { role, plc, tag: tagName, allow_write: true } },
          callbacks,
        );
      }
    } else {
      // checked → unchecked — DELETE the rule for a clean matrix
      if (rule) {
        deleteMutation.mutate(rule.id, callbacks);
      }
    }
  }

  return (
    <TableCell className="text-center">
      <input
        type="checkbox"
        checked={isChecked}
        disabled={isPending}
        onChange={(e) => handleChange(e.target.checked)}
        className="h-4 w-4 cursor-pointer disabled:cursor-not-allowed disabled:opacity-50"
        aria-label={`Allow ${role} to write ${plc}/${tagName}`}
        aria-invalid={error !== null}
      />
      {error && (
        <p role="alert" className="mt-1 text-xs text-destructive">
          {error}
        </p>
      )}
    </TableCell>
  );
}

function StaleRules({ rules }: { rules: ACLRule[] }) {
  const deleteStale = useDeleteStaleACLRules();

  return (
    <Card>
      <CardHeader>
        <CardTitle>Stale rules</CardTitle>
        <CardDescription>
          Their PLC or tag does not exist. A new PLC or tag with the same name
          would inherit these permissions.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>PLC</TableHead>
              <TableHead>Tag</TableHead>
              <TableHead>Role</TableHead>
              <TableHead>Write</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            {rules.map((r) => (
              <TableRow key={r.id}>
                <TableCell className="font-medium">{r.plc}</TableCell>
                <TableCell className="font-mono text-xs">{r.tag}</TableCell>
                <TableCell className="capitalize">{r.role}</TableCell>
                <TableCell>{r.allow_write ? "allowed" : "denied"}</TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
        <AlertDialog>
          <AlertDialogTrigger asChild>
            <Button variant="destructive" disabled={deleteStale.isPending}>
              Delete all stale rules
            </Button>
          </AlertDialogTrigger>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>Delete all stale rules?</AlertDialogTitle>
              <AlertDialogDescription>
                Every write rule whose PLC or tag does not exist is deleted. This
                action cannot be undone.
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>Cancel</AlertDialogCancel>
              <AlertDialogAction
                onClick={() => deleteStale.mutate()}
                className="bg-destructive text-destructive-foreground hover:bg-destructive/90"
              >
                Delete
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
        {deleteStale.isError && (
          <p role="alert" className="text-sm text-destructive">
            {deleteStale.error.message}
          </p>
        )}
      </CardContent>
    </Card>
  );
}

export function ACL() {
  const plcsQuery = usePLCs();
  const aclQuery = useACLRules();

  const plcsError = plcsQuery.error;
  const aclError = aclQuery.error;

  const isLoading = plcsQuery.isLoading || aclQuery.isLoading;
  const isError = plcsQuery.isError || aclQuery.isError;

  // Flatten PLCs → (plc, tag) pairs
  const tagKeys: TagKey[] = [];
  if (plcsQuery.data) {
    for (const plc of plcsQuery.data.data) {
      for (const tag of plc.tags) {
        tagKeys.push({ plc: plc.name, tag });
      }
    }
  }

  const rules = aclQuery.data?.data ?? [];
  const ruleMap = buildRuleMap(rules);
  const staleRules = rules.filter((r) => r.stale);

  const unavailable =
    (plcsError instanceof ApiError &&
      (plcsError.status === 404 || plcsError.status === 503)) ||
    (aclError instanceof ApiError &&
      (aclError.status === 404 || aclError.status === 503));

  return (
    <div className="space-y-6">
      <header>
        <h1 className="text-2xl font-semibold">Write Permissions</h1>
        <p className="text-sm text-muted-foreground">
          Role × tag write-permission matrix. Each cell lets the users of a
          role write a tag from the web, the API or a signed-in OPC UA client.
          Admin only.
        </p>
      </header>

      <Card>
        <CardHeader>
          <CardTitle>ACL matrix</CardTitle>
          <CardDescription>
            Check a cell to allow that role to write the tag. Uncheck to revoke.
            Changes take effect immediately; a failed change is shown in its
            cell and the cell keeps the permission the server holds.
          </CardDescription>
        </CardHeader>
        <CardContent>
          {unavailable ? (
            <p className="text-sm text-muted-foreground">
              ACL or PLC management API is not available on this gateway build.
            </p>
          ) : isLoading ? (
            <p className="text-sm text-muted-foreground">Loading…</p>
          ) : isError ? (
            <p className="text-sm text-destructive">
              {plcsError?.message ?? aclError?.message ?? "Failed to load data."}
            </p>
          ) : tagKeys.length === 0 ? (
            <p className="text-sm text-muted-foreground">
              No tags to govern yet. Add PLCs with tags first.
            </p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>PLC</TableHead>
                  <TableHead>Tag</TableHead>
                  {ROLES.map((role) => (
                    <TableHead key={role} className="text-center capitalize">
                      {role}
                    </TableHead>
                  ))}
                </TableRow>
              </TableHeader>
              <TableBody>
                {tagKeys.map(({ plc, tag }) => (
                  <TableRow key={`${plc}|${tag.name}`}>
                    <TableCell className="font-medium">{plc}</TableCell>
                    <TableCell className="font-mono text-xs">
                      {tag.name}
                      {!tag.writable && (
                        <span
                          className="ml-1 text-[10px] text-muted-foreground"
                          title="Master switch off — writes are denied regardless of ACL"
                        >
                          (read-only)
                        </span>
                      )}
                    </TableCell>
                    {ROLES.map((role) => (
                      <ACLCell
                        key={role}
                        role={role}
                        plc={plc}
                        tagName={tag.name}
                        rule={ruleMap.get(`${role}|${plc}|${tag.name}`)}
                      />
                    ))}
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {staleRules.length > 0 && <StaleRules rules={staleRules} />}
    </div>
  );
}
