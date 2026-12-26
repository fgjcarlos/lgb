import type { ComponentType, ReactNode } from "react";
import {
  Activity,
  Cpu,
  Database,
  Gauge,
  HardDriveDownload,
  MonitorDot,
  ScrollText,
  ShieldCheck,
  Stethoscope,
  Tags as TagsIcon,
  Users as UsersIcon,
} from "lucide-react";
import type { AuthUser } from "@/lib/jwt";
import { Dashboard } from "@/pages/Dashboard";
import { Tags } from "@/pages/Tags";
import { Historian } from "@/pages/Historian";
import { Diagnostics } from "@/pages/Diagnostics";
import { Backup } from "@/pages/Backup";
import { Users } from "@/pages/Users";
import { PLCs } from "@/pages/PLCs";
import { ACL } from "@/pages/ACL";
import { Audit } from "@/pages/Audit";
import { PLCStatusDetail, PLCStatusOverview } from "@/pages/PLCStatus";

export interface RouteEntry {
  path: string;
  label: string;
  icon: ComponentType<{ className?: string }>;
  requiredRole?: AuthUser["role"];
  /** Parameterised routes (e.g. detail pages) are reachable but not listed in the nav. */
  hideInNav?: boolean;
  element: ReactNode;
}

export const routes: RouteEntry[] = [
  {
    path: "/",
    label: "Dashboard",
    icon: Gauge,
    element: <Dashboard />,
  },
  {
    path: "/tags",
    label: "Tags",
    icon: TagsIcon,
    element: <Tags />,
  },
  {
    path: "/historian",
    label: "Historian",
    icon: Database,
    element: <Historian />,
  },
  {
    path: "/diagnostics",
    label: "Diagnostics",
    icon: Stethoscope,
    element: <Diagnostics />,
  },
  {
    path: "/plc-status",
    label: "PLC Status",
    icon: MonitorDot,
    element: <PLCStatusOverview />,
  },
  {
    // Viewer+: read-only status, unlike the admin-only /plcs CRUD page.
    path: "/plcs/:name/status",
    label: "PLC Status",
    icon: MonitorDot,
    hideInNav: true,
    element: <PLCStatusDetail />,
  },
  {
    path: "/plcs",
    label: "PLCs",
    icon: Cpu,
    requiredRole: "admin",
    element: <PLCs />,
  },
  {
    path: "/backup",
    label: "Backup",
    icon: HardDriveDownload,
    requiredRole: "admin",
    element: <Backup />,
  },
  {
    path: "/users",
    label: "Users",
    icon: UsersIcon,
    requiredRole: "admin",
    element: <Users />,
  },
  {
    path: "/acl",
    label: "Write ACL",
    icon: ShieldCheck,
    requiredRole: "admin",
    element: <ACL />,
  },
  {
    path: "/audit",
    label: "Audit log",
    icon: ScrollText,
    requiredRole: "admin",
    element: <Audit />,
  },
];

export const navIcon = Activity;
