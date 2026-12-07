import { useState } from "react";
import { createFileRoute, Link } from "@tanstack/react-router";
import { parameterRouteKey } from "@/lib/parameter-key";
import {
  useInstance,
  useInstanceUsage,
  useUpdateInstancePublic,
  useUpdateInstanceLimits,
  useUpdateInstanceRetention,
  useUpdateInstanceTagging,
  useParameters,
  useDeleteParameter,
  useVersion,
  type GlobalParameter,
  type InstanceInfo,
  type PublicEndpoints,
} from "@/api";
import { DeleteWindowWarning, formatSeconds } from "@/components/shared/RetentionDuration";
import { PageHeader } from "@/components/shared/PageHeader";
import { formatDateTime } from "@/lib/date-utils";
import { navItem } from "@/lib/navigation";
import { useAuth } from "@/contexts/AuthContext";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { Checkbox } from "@/components/ui/checkbox";
import { Badge } from "@/components/ui/badge";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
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
} from "@/components/ui/alert-dialog";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { ChevronDown, Pencil, Trash2 } from "lucide-react";
import { toast } from "sonner";

export const Route = createFileRoute("/_authenticated/settings/")({
  component: SettingsPage,
});

function SettingsPage() {
  const { user } = useAuth();
  const isAdmin = user?.roles?.includes("admin") ?? false;

  if (!isAdmin) {
    return (
      <div className="space-y-6">
        <PageHeader
          icon={navItem("/settings")!.icon}
          title="Settings"
          description="Instance configuration and public endpoint advertisement"
        />
        <Card>
          <CardContent className="pt-6">
            <p className="text-muted-foreground">
              Settings are only available to administrators.
            </p>
          </CardContent>
        </Card>
      </div>
    );
  }

  return (
    <div className="space-y-6">
      <PageHeader
        icon={navItem("/settings")!.icon}
        title="Settings"
        description="Instance configuration and public endpoint advertisement"
      />
      <LocalListenersSection />
      <LimitsSection />
      <RetentionSection />
      <TaggingSection />
      <PublicAdvertisementSection />
      <UsagePingSection />
      <RawParametersSection />
    </div>
  );
}

function LimitsSection() {
  const { data: instance } = useInstance();

  // Keyed on load so the inputs pick up the fetched values once, without a
  // controlled-vs-fetched tug of war on every re-render.
  return (
    <LimitsForm
      key={instance ? "loaded" : "init"}
      statementTimeout={instance?.limits?.statement_timeout ?? ""}
      resolvedSeconds={instance?.resolved_limits?.statement_timeout_seconds ?? 0}
      resolvedSource={instance?.resolved_limits?.statement_timeout_source ?? ""}
    />
  );
}

function LimitsForm({
  statementTimeout,
  resolvedSeconds,
  resolvedSource,
}: {
  statementTimeout: string;
  resolvedSeconds: number;
  resolvedSource: string;
}) {
  const updateLimits = useUpdateInstanceLimits({
    onSuccess: () => toast.success("Limits saved"),
    onError: (e) => toast.error(e.message),
  });

  const [value, setValue] = useState(statementTimeout);

  const effective = resolvedSeconds > 0 ? `${resolvedSeconds}s` : "no limit";

  // "no limit because an admin set 0" and "no limit because nobody set
  // anything" are different facts, and the source is the only thing that tells
  // them apart.
  const sourceLabel =
    resolvedSource === "parameter"
      ? "from this setting"
      : resolvedSource === "env"
        ? "from DBB_STATEMENT_TIMEOUT"
        : "nothing is configured";

  return (
    <Card data-testid="limits-section">
      <CardHeader>
        <CardTitle>Limits</CardTitle>
        <CardDescription>
          Instance-wide limits every grant inherits unless its definition says
          otherwise. A grant definition can set its own per-statement timeout,
          including <code className="text-xs">0</code> for &ldquo;no
          limit&rdquo; — which is how a dump or ETL definition stays usable.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="space-y-2">
          <Label htmlFor="statement-timeout">Statement timeout</Label>
          <Input
            id="statement-timeout"
            data-testid="limits-statement-timeout-input"
            placeholder="e.g. 30s, 5m — empty falls back to DBB_STATEMENT_TIMEOUT"
            value={value}
            onChange={(e) => setValue(e.target.value)}
          />
          <p className="text-sm text-muted-foreground">
            How long any single statement may run before dbbat cancels it and
            ends the session. A Go duration (<code className="text-xs">30s</code>,{" "}
            <code className="text-xs">5m</code>). Leave empty to fall back to the{" "}
            <code className="text-xs">DBB_STATEMENT_TIMEOUT</code> environment
            variable; use <code className="text-xs">0</code> to disable the
            limit outright.
          </p>
          <p className="text-sm text-muted-foreground">
            Currently in effect: <strong>{effective}</strong> ({sourceLabel}).
          </p>
        </div>
        <Button
          data-testid="limits-save-button"
          onClick={() => updateLimits.mutate({ statement_timeout: value })}
          disabled={updateLimits.isPending}
        >
          {updateLimits.isPending ? "Saving..." : "Save limits"}
        </Button>
      </CardContent>
    </Card>
  );
}

function RetentionSection() {
  const { data: instance } = useInstance();

  return (
    <RetentionForm
      key={instance ? "loaded" : "init"}
      archiveAfter={instance?.retention?.archive_after ?? ""}
      deleteAfter={instance?.retention?.delete_after ?? ""}
      resolved={instance?.resolved_retention}
    />
  );
}

function describeWindow(seconds: number, source: string): string {
  if (seconds <= 0) return "never";
  const origin =
    source === "parameter"
      ? "from this setting"
      : source === "env"
        ? "from the environment"
        : "";
  return `${formatSeconds(seconds)} ${origin}`.trim();
}

function RetentionForm({
  archiveAfter,
  deleteAfter,
  resolved,
}: {
  archiveAfter: string;
  deleteAfter: string;
  resolved?: InstanceInfo["resolved_retention"];
}) {
  const update = useUpdateInstanceRetention({
    onSuccess: () => toast.success("Retention saved"),
    onError: (e) => toast.error(e.message),
  });
  const [archive, setArchive] = useState(archiveAfter);
  const [del, setDel] = useState(deleteAfter);
  const archiveEnabled = resolved?.archive_enabled ?? false;
  // A non-empty, non-zero delete window that differs from what is stored can
  // destroy data already in the store at the next sweep.
  const destructive = del !== deleteAfter && del !== "" && del !== "0";

  return (
    <Card data-testid="retention-section">
      <CardHeader>
        <CardTitle>Retention</CardTitle>
        <CardDescription>
          How long closed sessions stay in PostgreSQL and in the archive. Go
          durations (<code className="text-xs">720h</code>); empty falls back to
          the environment, <code className="text-xs">0</code> means never. A
          server group or a server can override both. Nothing is archived or
          deleted until a window is set.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="space-y-2">
          <Label htmlFor="retention-archive-after">Archive after</Label>
          <Input
            id="retention-archive-after"
            data-testid="retention-archive-after-input"
            placeholder="e.g. 168h"
            value={archive}
            disabled={!archiveEnabled}
            onChange={(e) => setArchive(e.target.value)}
          />
          <p
            className="text-sm text-muted-foreground"
            data-testid="retention-archive-after-effective"
          >
            {archiveEnabled
              ? `Currently in effect: ${describeWindow(resolved?.archive_after_seconds ?? 0, resolved?.archive_after_source ?? "")}.`
              : "No archive bucket is configured (DBB_ARCHIVE_URL): nothing is archived."}
          </p>
        </div>
        <div className="space-y-2">
          <Label htmlFor="retention-delete-after">Delete after</Label>
          <Input
            id="retention-delete-after"
            data-testid="retention-delete-after-input"
            placeholder="e.g. 8760h"
            value={del}
            onChange={(e) => setDel(e.target.value)}
          />
          <p
            className="text-sm text-muted-foreground"
            data-testid="retention-delete-after-effective"
          >
            Currently in effect:{" "}
            {describeWindow(
              resolved?.delete_after_seconds ?? 0,
              resolved?.delete_after_source ?? "",
            )}
            .
          </p>
        </div>
        {destructive && <DeleteWindowWarning testId="retention-delete-warning" />}
        <Button
          data-testid="retention-save-button"
          onClick={() => update.mutate({ archive_after: archive, delete_after: del })}
          disabled={update.isPending}
        >
          {update.isPending ? "Saving..." : "Save retention"}
        </Button>
      </CardContent>
    </Card>
  );
}

// The sample tag the settings page renders, so an operator can see what the
// target database will receive before turning the feature on. The version
// comes from /version; the shape (not the values) is the point.
function sampleTag(version: string): string {
  return `/*dbbat='${version}',user='alice',conn='a1b2c3d4e5f6',grant='readonly-prod'*/`;
}

// "from this setting" and "from DBB_QUERY_TAGGING" are different facts: the
// first survives a redeploy, the second is the deployment's own default.
function taggingSourceLabel(source: string): string {
  return source === "parameter"
    ? "from this setting"
    : source === "env"
      ? "from DBB_QUERY_TAGGING"
      : "nothing is configured";
}

function TaggingSection() {
  const { data: instance } = useInstance();
  const { data: version } = useVersion();

  // Keyed on load so the inputs pick up the fetched values once, without a
  // controlled-vs-fetched tug of war on every re-render.
  return (
    <TaggingForm
      key={
        instance?.resolved_tagging ? "loaded" : "init"
      }
      enabled={instance?.resolved_tagging?.enabled ?? false}
      enabledSource={instance?.resolved_tagging?.enabled_source ?? ""}
      oracle={instance?.resolved_tagging?.oracle ?? "off"}
      oracleSource={instance?.resolved_tagging?.oracle_source ?? ""}
      buildVersion={version?.build_version ?? "0.0.0"}
    />
  );
}

function TaggingForm({
  enabled,
  enabledSource,
  oracle,
  oracleSource,
  buildVersion,
}: {
  enabled: boolean;
  enabledSource: string;
  oracle: string;
  oracleSource: string;
  buildVersion: string;
}) {
  const updateTagging = useUpdateInstanceTagging({
    onSuccess: () => toast.success("Tagging settings saved"),
    onError: (e) => toast.error(e.message),
  });

  const [enabledValue, setEnabledValue] = useState(enabled);
  const [oracleValue, setOracleValue] = useState(oracle);

  const oracleSourceLabel =
    oracleSource === "parameter"
      ? "from this setting"
      : oracleSource === "env"
        ? "from DBB_QUERY_TAGGING_ORACLE"
        : "nothing is configured";

  return (
    <Card data-testid="tagging-section">
      <CardHeader>
        <CardTitle>Statement tagging</CardTitle>
        <CardDescription>
          Prepends a sqlcommenter-style comment carrying the dbbat identity to
          every statement forwarded to the target, so the target&rsquo;s own
          tooling (RDS Performance Insights,{" "}
          <code className="text-xs">pg_stat_statements</code>, the slow log) can
          attribute the load to a dbbat user instead of to the one shared role
          every session logs in as. It changes the bytes the target receives,
          which is why it ships off.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        <div className="space-y-2">
          <div className="flex items-center gap-2">
            <Checkbox
              id="tagging-enabled"
              data-testid="tagging-enabled-checkbox"
              checked={enabledValue}
              onCheckedChange={(v) => setEnabledValue(v === true)}
            />
            <Label htmlFor="tagging-enabled">
              Tag statements on PostgreSQL, MySQL/MariaDB and MongoDB
            </Label>
          </div>
          <p className="text-sm text-muted-foreground">
            Currently: <strong>{enabledValue ? "on" : "off"}</strong> (
            {taggingSourceLabel(enabledSource)}).
          </p>
        </div>

        <div className="space-y-2">
          <Label htmlFor="tagging-oracle">Oracle tagging</Label>
          <Select value={oracleValue} onValueChange={setOracleValue}>
            <SelectTrigger id="tagging-oracle" data-testid="tagging-oracle-select">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="off">off</SelectItem>
              <SelectItem value="user">user</SelectItem>
            </SelectContent>
          </Select>
          <p className="text-sm text-muted-foreground">
            Oracle&rsquo;s own switch, separate on purpose:{" "}
            <code className="text-xs">V$SQL</code> keys on statement text, so
            each distinct tag holds its own shared-pool cursor — roughly one
            cursor and ~48KB per dbbat <em>user</em>, versus hundreds of MB for
            a per-connection tag. Measured on Oracle 23ai; see{" "}
            <code className="text-xs">docs/oracle.md</code>. Currently:{" "}
            <strong>{oracleValue}</strong> ({oracleSourceLabel}).
          </p>
        </div>

        <div className="space-y-1">
          <Label>What the target will receive</Label>
          <p
            className="font-mono text-xs break-all rounded bg-muted p-2"
            data-testid="tagging-sample"
          >
            {sampleTag(buildVersion)}
          </p>
        </div>

        <p className="text-sm text-muted-foreground">
          Applies to <strong>new sessions</strong> — a session already running
          keeps the decision it authenticated under, so a statement is never
          tagged on some executions and not others. See live sessions on the{" "}
          <Link
            to="/connections"
            search={(prev) => ({ ...prev, size: prev.size ?? 20 })}
            className="underline"
            data-testid="tagging-connections-link"
          >
            connections page
          </Link>{" "}
          and terminate one to make it reconnect.
        </p>

        <Button
          data-testid="tagging-save-button"
          onClick={() =>
            updateTagging.mutate({
              enabled: enabledValue,
              oracle: oracleValue === "user" ? "user" : "off",
            })
          }
          disabled={updateTagging.isPending}
        >
          {updateTagging.isPending ? "Saving..." : "Save tagging"}
        </Button>
      </CardContent>
    </Card>
  );
}

interface ListenerRow {
  protocol: string;
  address: string;
}function ListenerTable({ rows }: { rows: ListenerRow[] }) {
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>Protocol</TableHead>
          <TableHead>Bound address</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map((row) => (
          <TableRow key={row.protocol}>
            <TableCell>{row.protocol}</TableCell>
            <TableCell className="font-mono text-sm">
              {row.address || <span className="text-muted-foreground italic">disabled</span>}
            </TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  );
}

function LocalListenersSection() {
  const { data: instance } = useInstance();

  const httpRows: ListenerRow[] = [
    { protocol: "API / Web UI", address: instance?.listen.api ?? "" },
  ];
  const tcpRows: ListenerRow[] = [
    { protocol: "PostgreSQL", address: instance?.listen.pg ?? "" },
    { protocol: "Oracle", address: instance?.listen.ora ?? "" },
    { protocol: "MySQL", address: instance?.listen.mysql ?? "" },
    { protocol: "MongoDB", address: instance?.listen.mongo ?? "" },
    { protocol: "SQL Server", address: instance?.listen.mssql ?? "" },
  ];

  return (
    <Card data-testid="local-listeners-section" className="bg-muted/40">
      <CardHeader>
        <CardTitle>Local listeners</CardTitle>
        <CardDescription>
          These are the addresses this server process is bound to. Change
          them via <code className="text-xs">DBB_LISTEN_*</code> environment
          variables and restart.
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-6">
        <div data-testid="http-listener-group" className="space-y-2">
          <div>
            <h4 className="text-sm font-medium">HTTP — API / Web UI</h4>
            <p className="text-xs text-muted-foreground">
              Put an HTTP reverse proxy / ingress in front of this port for
              the browser and REST API.
            </p>
          </div>
          <ListenerTable rows={httpRows} />
        </div>
        <div data-testid="tcp-listener-group" className="space-y-2">
          <div>
            <h4 className="text-sm font-medium">TCP — SQL proxies</h4>
            <p className="text-xs text-muted-foreground">
              Put a TCP load balancer in front of these ports for SQL
              clients connecting through dbbat.
            </p>
          </div>
          <ListenerTable rows={tcpRows} />
        </div>
      </CardContent>
    </Card>
  );
}

function resolveHost(protoHost: string | undefined, defaultHost: string): string {
  return protoHost || defaultHost || "";
}

function resolvePort(override: number | null | undefined, listenAddr: string | undefined): string {
  if (override != null) return String(override);
  if (!listenAddr) return "disabled";
  const parts = listenAddr.split(":");
  return parts[parts.length - 1] ?? "";
}

function PublicAdvertisementSection() {
  const { data: instance } = useInstance();
  const pub = instance?.public;
  const listen = instance?.listen;

  return (
    <PublicAdvertisementForm key={pub ? "loaded" : "init"} pub={pub} listen={listen} />
  );
}

function PublicAdvertisementForm({
  pub,
  listen,
}: {
  pub: PublicEndpoints | undefined;
  listen: InstanceInfo["listen"] | undefined;
}) {
  const updatePublic = useUpdateInstancePublic({
    onSuccess: () => toast.success("Settings saved"),
    onError: (e) => toast.error(e.message),
  });

  const [webUIURL, setWebUIURL] = useState(pub?.web_ui_url ?? "");
  const [host, setHost] = useState(pub?.host ?? "");
  const [pgHostOverride, setPgHostOverride] = useState(pub?.pg_host ?? "");
  const [pgPortOverride, setPgPortOverride] = useState(
    pub?.pg_port != null ? String(pub.pg_port) : ""
  );
  const [pgOverrideEnabled, setPgOverrideEnabled] = useState(
    !!(pub?.pg_host || pub?.pg_port != null)
  );
  const [oraHostOverride, setOraHostOverride] = useState(pub?.ora_host ?? "");
  const [oraPortOverride, setOraPortOverride] = useState(
    pub?.ora_port != null ? String(pub.ora_port) : ""
  );
  const [oraOverrideEnabled, setOraOverrideEnabled] = useState(
    !!(pub?.ora_host || pub?.ora_port != null)
  );
  const [mysqlHostOverride, setMysqlHostOverride] = useState(pub?.mysql_host ?? "");
  const [mysqlPortOverride, setMysqlPortOverride] = useState(
    pub?.mysql_port != null ? String(pub.mysql_port) : ""
  );
  const [mysqlOverrideEnabled, setMysqlOverrideEnabled] = useState(
    !!(pub?.mysql_host || pub?.mysql_port != null)
  );
  const [mongoHostOverride, setMongoHostOverride] = useState(pub?.mongo_host ?? "");
  const [mongoPortOverride, setMongoPortOverride] = useState(
    pub?.mongo_port != null ? String(pub.mongo_port) : ""
  );
  const [mongoOverrideEnabled, setMongoOverrideEnabled] = useState(
    !!(pub?.mongo_host || pub?.mongo_port != null)
  );
  const [mssqlHostOverride, setMssqlHostOverride] = useState(pub?.mssql_host ?? "");
  const [mssqlPortOverride, setMssqlPortOverride] = useState(
    pub?.mssql_port != null ? String(pub.mssql_port) : ""
  );
  const [mssqlOverrideEnabled, setMssqlOverrideEnabled] = useState(
    !!(pub?.mssql_host || pub?.mssql_port != null)
  );

  const handleSave = () => {
    const body: PublicEndpoints = {
      host,
      pg_host: pgOverrideEnabled ? pgHostOverride : "",
      pg_port: pgOverrideEnabled && pgPortOverride ? parseInt(pgPortOverride, 10) : null,
      ora_host: oraOverrideEnabled ? oraHostOverride : "",
      ora_port: oraOverrideEnabled && oraPortOverride ? parseInt(oraPortOverride, 10) : null,
      mysql_host: mysqlOverrideEnabled ? mysqlHostOverride : "",
      mysql_port: mysqlOverrideEnabled && mysqlPortOverride ? parseInt(mysqlPortOverride, 10) : null,
      mongo_host: mongoOverrideEnabled ? mongoHostOverride : "",
      mongo_port: mongoOverrideEnabled && mongoPortOverride ? parseInt(mongoPortOverride, 10) : null,
      mssql_host: mssqlOverrideEnabled ? mssqlHostOverride : "",
      mssql_port: mssqlOverrideEnabled && mssqlPortOverride ? parseInt(mssqlPortOverride, 10) : null,
      web_ui_url: webUIURL,
    };
    updatePublic.mutate(body);
  };

  return (
    <div className="space-y-6">
      <Card data-testid="web-ui-host-section">
        <CardHeader>
          <CardTitle>Web UI host</CardTitle>
          <CardDescription>
            Where the browser and REST API are reached, behind an HTTP
            ingress / reverse proxy — e.g.{" "}
            <code className="text-xs">https://dbbat.company.com</code>. Falls
            back to the <code className="text-xs">DBB_PUBLIC_URL</code>{" "}
            environment variable when unset. Used for Slack deep-links and
            other absolute links dbbat generates. Distinct from the
            connection host below — these are two separate network paths.
          </CardDescription>
        </CardHeader>
        <CardContent>
          <div className="space-y-2">
            <Label htmlFor="web-ui-url">Web UI host / public base URL</Label>
            <Input
              id="web-ui-url"
              data-testid="public-web-ui-url-input"
              placeholder="e.g. https://dbbat.company.com"
              value={webUIURL}
              onChange={(e) => setWebUIURL(e.target.value)}
            />
          </div>
        </CardContent>
      </Card>

      <Card data-testid="connection-host-section">
        <CardHeader>
          <CardTitle>Connection host</CardTitle>
          <CardDescription>
            Where SQL clients connect to the PostgreSQL / Oracle / MySQL
            proxies, via direct access or a TCP load balancer — e.g.{" "}
            <code className="text-xs">db.company.com</code>. Configure the
            host and ports that clients should use to connect through the
            proxy. Distinct from the Web UI host above.
          </CardDescription>
        </CardHeader>
        <CardContent className="space-y-6">
          <div className="space-y-2">
            <Label htmlFor="public-host">Default connection host</Label>
            <Input
              id="public-host"
              data-testid="public-host-input"
              placeholder="e.g. db.company.com"
              value={host}
              onChange={(e) => setHost(e.target.value)}
            />
          </div>

          <ProtocolOverrideRow
            protocol="PostgreSQL"
            listenAddr={listen?.pg}
            defaultHost={host}
            enabled={pgOverrideEnabled}
            onEnabledChange={setPgOverrideEnabled}
            hostValue={pgHostOverride}
            onHostChange={setPgHostOverride}
            portValue={pgPortOverride}
            onPortChange={setPgPortOverride}
            hostTestId="public-pg-host-input"
            portTestId="public-pg-port-input"
          />

          <ProtocolOverrideRow
            protocol="Oracle"
            listenAddr={listen?.ora}
            defaultHost={host}
            enabled={oraOverrideEnabled}
            onEnabledChange={setOraOverrideEnabled}
            hostValue={oraHostOverride}
            onHostChange={setOraHostOverride}
            portValue={oraPortOverride}
            onPortChange={setOraPortOverride}
            hostTestId="public-ora-host-input"
            portTestId="public-ora-port-input"
          />

          <ProtocolOverrideRow
            protocol="MySQL"
            listenAddr={listen?.mysql}
            defaultHost={host}
            enabled={mysqlOverrideEnabled}
            onEnabledChange={setMysqlOverrideEnabled}
            hostValue={mysqlHostOverride}
            onHostChange={setMysqlHostOverride}
            portValue={mysqlPortOverride}
            onPortChange={setMysqlPortOverride}
            hostTestId="public-mysql-host-input"
            portTestId="public-mysql-port-input"
          />

          <ProtocolOverrideRow
            protocol="MongoDB"
            listenAddr={listen?.mongo}
            defaultHost={host}
            enabled={mongoOverrideEnabled}
            onEnabledChange={setMongoOverrideEnabled}
            hostValue={mongoHostOverride}
            onHostChange={setMongoHostOverride}
            portValue={mongoPortOverride}
            onPortChange={setMongoPortOverride}
            hostTestId="public-mongo-host-input"
            portTestId="public-mongo-port-input"
          />

          <ProtocolOverrideRow
            protocol="SQL Server"
            listenAddr={listen?.mssql}
            defaultHost={host}
            enabled={mssqlOverrideEnabled}
            onEnabledChange={setMssqlOverrideEnabled}
            hostValue={mssqlHostOverride}
            onHostChange={setMssqlHostOverride}
            portValue={mssqlPortOverride}
            onPortChange={setMssqlPortOverride}
            hostTestId="public-mssql-host-input"
            portTestId="public-mssql-port-input"
          />
        </CardContent>
      </Card>

      <Button
        data-testid="save-public-settings-btn"
        onClick={handleSave}
        disabled={updatePublic.isPending}
      >
        {updatePublic.isPending ? "Saving…" : "Save"}
      </Button>
    </div>
  );
}

interface ProtocolOverrideRowProps {
  protocol: string;
  listenAddr: string | undefined;
  defaultHost: string;
  enabled: boolean;
  onEnabledChange: (v: boolean) => void;
  hostValue: string;
  onHostChange: (v: string) => void;
  portValue: string;
  onPortChange: (v: string) => void;
  hostTestId: string;
  portTestId: string;
}

function ProtocolOverrideRow({
  protocol,
  listenAddr,
  defaultHost,
  enabled,
  onEnabledChange,
  hostValue,
  onHostChange,
  portValue,
  onPortChange,
  hostTestId,
  portTestId,
}: ProtocolOverrideRowProps) {
  const resolvedHost = resolveHost(enabled ? hostValue : undefined, defaultHost);
  const resolvedPort = resolvePort(
    enabled && portValue ? parseInt(portValue, 10) : null,
    listenAddr
  );
  const resolvedLabel =
    resolvedHost ? `${resolvedHost}:${resolvedPort}` : resolvedPort;

  return (
    <div className="rounded-md border p-4 space-y-3">
      <div className="flex items-center justify-between">
        <span className="font-medium">{protocol}</span>
        <div className="flex items-center gap-2">
          <span className="text-sm text-muted-foreground">Override</span>
          <Switch checked={enabled} onCheckedChange={onEnabledChange} />
        </div>
      </div>
      {enabled && (
        <div className="grid grid-cols-2 gap-3">
          <div className="space-y-1">
            <Label className="text-xs">Host override</Label>
            <Input
              data-testid={hostTestId}
              placeholder="(use default host)"
              value={hostValue}
              onChange={(e) => onHostChange(e.target.value)}
            />
          </div>
          <div className="space-y-1">
            <Label className="text-xs">Port override</Label>
            <Input
              data-testid={portTestId}
              placeholder="(use local port)"
              type="number"
              value={portValue}
              onChange={(e) => onPortChange(e.target.value)}
            />
          </div>
        </div>
      )}
      <div className="text-xs text-muted-foreground flex items-center gap-1">
        Resolved:
        <Badge variant="secondary" className="font-mono">
          {resolvedLabel || "—"}
        </Badge>
      </div>
    </div>
  );
}

const usageDisabledReasons: Record<string, string> = {
  opt_out: "Opted out with DBB_I_USE_BUT_DONT_WANT_TO_HELP",
  run_mode: "Not sent in this run mode (test, demo or dev)",
  dev_build: "Not sent from a development build",
  no_url: "No receiver URL configured",
};

function UsagePingSection() {
  const { data: usage, isLoading, isError } = useInstanceUsage();

  return (
    <Card data-testid="usage-ping-card">
      <CardHeader>
        <CardTitle>Usage ping</CardTitle>
        <CardDescription>
          A daily anonymous ping tells the DBBat maintainers which versions and
          features are in use. Below is its exact payload. Opting out is an
          environment decision: set{" "}
          <code data-testid="usage-ping-opt-out-var">
            {usage?.opt_out_env_var ?? "DBB_I_USE_BUT_DONT_WANT_TO_HELP"}
          </code>{" "}
          to <code>true</code>.{" "}
          <a
            href="https://dbbat.com/docs/configuration/usage-ping"
            target="_blank"
            rel="noreferrer"
            className="underline"
            data-testid="usage-ping-docs-link"
          >
            Learn more
          </a>
        </CardDescription>
      </CardHeader>
      <CardContent className="space-y-4">
        {isLoading && <p className="text-sm text-muted-foreground">Loading...</p>}
        {isError && (
          <p className="text-sm text-destructive" data-testid="usage-ping-error">
            Could not load the usage ping state.
          </p>
        )}
        {usage && (
          <>
            <dl className="grid grid-cols-[10rem_1fr] gap-y-2 text-sm">
              <dt className="text-muted-foreground">Status</dt>
              <dd data-testid="usage-ping-status">
                <Badge variant={usage.enabled ? "default" : "secondary"}>
                  {usage.enabled ? "Enabled" : "Disabled"}
                </Badge>
              </dd>
              {!usage.enabled && usage.disabled_reason && (
                <>
                  <dt className="text-muted-foreground">Reason</dt>
                  <dd data-testid="usage-ping-reason">
                    {usageDisabledReasons[usage.disabled_reason] ??
                      usage.disabled_reason}{" "}
                    (<code>{usage.disabled_reason}</code>)
                  </dd>
                </>
              )}
              <dt className="text-muted-foreground">Endpoint</dt>
              <dd className="break-all" data-testid="usage-ping-endpoint">
                {usage.endpoint || "-"}
              </dd>
              {usage.next_ping_at && (
                <>
                  <dt className="text-muted-foreground">Next ping</dt>
                  <dd data-testid="usage-ping-next">
                    {formatDateTime(usage.next_ping_at)}
                  </dd>
                </>
              )}
              <dt className="text-muted-foreground">Last sent</dt>
              <dd data-testid="usage-ping-last-sent">
                {usage.last_sent_at ? formatDateTime(usage.last_sent_at) : "Never"}
              </dd>
              <dt className="text-muted-foreground">Last result</dt>
              <dd data-testid="usage-ping-last-status">
                {usage.last_status || "-"}
              </dd>
            </dl>
            <Collapsible data-testid="usage-ping-payload-section">
              <CollapsibleTrigger asChild>
                <Button
                  variant="outline"
                  size="sm"
                  data-testid="usage-ping-payload-toggle"
                >
                  <ChevronDown className="mr-2 h-4 w-4" />
                  Show payload
                </Button>
              </CollapsibleTrigger>
              <CollapsibleContent>
                <pre
                  className="mt-3 max-h-96 overflow-auto rounded-md bg-muted p-3 text-xs"
                  data-testid="usage-ping-payload"
                >
                  {JSON.stringify(usage.payload, null, 2)}
                </pre>
              </CollapsibleContent>
            </Collapsible>
          </>
        )}
      </CardContent>
    </Card>
  );
}

function RawParametersSection() {
  const { data: params, isLoading } = useParameters();
  const deleteParam = useDeleteParameter({
    onSuccess: () => toast.success("Parameter deleted"),
    onError: (e) => toast.error(e.message),
  });

  const [deleteTarget, setDeleteTarget] = useState<GlobalParameter | null>(null);

  return (
    <Collapsible data-testid="raw-parameters-section">
      <Card>
        <CardHeader>
          <CollapsibleTrigger asChild>
            <div className="flex items-center justify-between cursor-pointer select-none">
              <div>
                <CardTitle>Raw parameters</CardTitle>
                <CardDescription>
                  All stored global parameters across all groups.
                </CardDescription>
              </div>
              <ChevronDown className="h-4 w-4 text-muted-foreground transition-transform [[data-state=open]_&]:rotate-180" />
            </div>
          </CollapsibleTrigger>
        </CardHeader>
        <CollapsibleContent>
          <CardContent>
            {isLoading ? (
              <p className="text-sm text-muted-foreground">Loading…</p>
            ) : !params?.length ? (
              <p className="text-sm text-muted-foreground">
                No parameters stored yet.
              </p>
            ) : (
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>Group</TableHead>
                    <TableHead>Key</TableHead>
                    <TableHead>Value</TableHead>
                    <TableHead className="w-20">Actions</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {params.map((p) => (
                    <TableRow key={p.uid}>
                      <TableCell className="font-mono text-xs">
                        {p.group_key}
                      </TableCell>
                      <TableCell className="font-mono text-xs">
                        {p.key}
                      </TableCell>
                      <TableCell className="font-mono text-xs max-w-xs truncate">
                        {p.value}
                      </TableCell>
                      <TableCell>
                        <div className="flex gap-1">
                          <Button
                            asChild
                            variant="ghost"
                            size="icon"
                            data-testid={`edit-parameter-${p.group_key}-${p.key}`}
                            aria-label={`Edit ${p.group_key} / ${p.key}`}
                          >
                            <Link
                              to="/settings/parameters/$key"
                              params={{ key: parameterRouteKey(p) }}
                            >
                              <Pencil className="h-4 w-4" />
                            </Link>
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="text-destructive hover:text-destructive"
                            onClick={() => setDeleteTarget(p)}
                            data-testid={`delete-parameter-${p.group_key}-${p.key}`}
                            aria-label={`Delete ${p.group_key} / ${p.key}`}
                          >
                            <Trash2 className="h-4 w-4" />
                          </Button>
                        </div>
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
          </CardContent>
        </CollapsibleContent>
      </Card>

      {/* Delete confirmation dialog */}
      <AlertDialog
        open={!!deleteTarget}
        onOpenChange={(o) => !o && setDeleteTarget(null)}
      >
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete parameter?</AlertDialogTitle>
            <AlertDialogDescription>
              This will soft-delete{" "}
              <code>
                {deleteTarget?.group_key}/{deleteTarget?.key}
              </code>
              . It can be re-created with the same key.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              onClick={() => {
                if (!deleteTarget) return;
                deleteParam.mutate(
                  { group: deleteTarget.group_key, key: deleteTarget.key },
                  { onSuccess: () => setDeleteTarget(null) }
                );
              }}
            >
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Collapsible>
  );
}
