---
change: opcua-write-surface
phase: archive-report
date: 2026-12-26
status: archived
---

# Archive Report: opcua-write-surface

Implemented and merged to main in PRs #106–#111; archived late (#205).

## Specs synced

| Domain | Requirements | Action |
|--------|--------------|--------|
| `tag-write-acl` | TWA-OPCUA-3.3 | Added |
| `tag-write-acl` | TWA-ENFORCE-2.1, TWA-AUDIT-4.1 | Replaced by the delta |
| `plc` | PCS-CFG-5.3 | Added |

## Left open

A write that the PLC rejects after its audit event leaves no record of the
failure (#197). OPC UA clients are not identified, so writes are authorized by
tag only (#201, ADR-0010).
