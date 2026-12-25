import { useEffect, useMemo, useState, type ReactNode } from "react";
import type { ReprocessJob } from "./api/client";
import { fetchSession, signOut, type SessionInfo } from "./api/session";
import { AccuracyView } from "./components/AccuracyView";
import { AlertEmails } from "./components/AlertEmails";
import { AlertLimits } from "./components/AlertLimits";
import { AlertsView } from "./components/AlertsView";
import { ApiKeys } from "./components/ApiKeys";
import { DriftQuery, type JobRef } from "./components/DriftQuery";
import { Footer } from "./components/Footer";
import { HealthView } from "./components/HealthView";
import { ModelsView } from "./components/ModelsView";
import { RepairView } from "./components/RepairView";
import { ReprocessView } from "./components/ReprocessView";
import { SessionBar } from "./components/SessionBar";
import { SignInScreen } from "./components/SignInScreen";
import { Team } from "./components/Team";
import { useCatalog } from "./components/useCatalog";
import { canSeeKeys } from "./lib/keys";
import { signInReason } from "./lib/signin";
import { VersionPicker } from "./components/VersionPicker";
import { panelId, tabId, ViewTabs, type View } from "./components/ViewTabs";
import { DEFAULT_JOB_RESOLUTION, initialFormState, type QueryFormState } from "./lib/query";
import { TIME_NOTE } from "./lib/time";

/**
 * Minimal drift dashboard (EDD §33, ADR-0004): one query against
 * GET /v1/models/{id}/versions/{version_id}/drift and one chart per series.
 * Task 32 (ADR-0022) adds a second view, Reprocess jobs, switched by tabs;
 * the model and version IDs are shared by the views. Task 33 (ADR-0023)
 * adds a third, Alerts; Task 39D (ADR-0032) Accuracy and the results
 * download; Task 39E (ADR-0033) Models, and picking a model by its name;
 * Task 43 (ADR-0035) Repair; Task 44 (ADR-0036) limits and e-mail
 * addresses under Alerts; Task 45 (ADR-0037) Settings: API keys and Team;
 * Task 42 (ADR-0040) Health, for the operator of the platform.
 *
 * Authentication: the API Gateway's browser login (Task 24, ADR-0014), in
 * development too (the dev server forwards /auth and /v1 to a gateway or
 * the local mock). The page and the API share one origin; the session is
 * an HttpOnly cookie the dashboard never sees, sent with every /v1 call.
 * Sign in is a link to /auth/login, Create account to /auth/register; sign out posts to /auth/logout and then
 * goes to the provider's end-session URL.
 */
export function App({ navigate = (url: string) => window.location.assign(url) }: { navigate?: (url: string) => void }) {
  return <SignedInApp navigate={navigate} />;
}

type SessionView = { kind: "checking" } | { kind: "signed-out" } | { kind: "unavailable" } | { kind: "signed-in"; info: SessionInfo };

function SignedInApp({ navigate }: { navigate: (url: string) => void }) {
  const [session, setSession] = useState<SessionView>({ kind: "checking" });
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    let live = true;
    void fetchSession().then((r) => {
      if (live) setSession(r);
    });
    return () => {
      live = false;
    };
  }, []);

  const doSignOut = async () => {
    setBusy(true);
    navigate(await signOut());
  };

  if (session.kind !== "signed-in") {
    return <SignInScreen state={session.kind} reason={signInReason(window.location.search)} />;
  }
  return (
    <Workspace
      token=""
      role={session.info.role}
      operator={session.info.operator}
      topbar={<SessionBar info={session.info} busy={busy} onSignOut={() => void doSignOut()} />}
      onUnauthorized={() => setSession({ kind: "signed-out" })}
    />
  );
}

const VIEW_TEXT: Record<View, { title: string; lead: string }> = {
  models: { title: "Models", lead: "Register a model and upload its data." },
  drift: { title: "Drift", lead: "Identify which model inputs have changed." },
  accuracy: { title: "Accuracy", lead: "Monitor prediction accuracy over time." },
  repair: { title: "Repair", lead: "Train a replacement model and compare it with the current one." },
  reprocess: { title: "Reprocess jobs", lead: "Recalculate drift results for earlier dates using a different baseline." },
  alerts: { title: "Alerts", lead: "Review and manage alerts." },
  settings: { title: "Settings", lead: "Manage API keys and team members." },
  health: { title: "Health", lead: "Check that the platform is working." },
};

interface WorkspaceProps {
  token: string;
  role: string | undefined;
  /** Runs the platform: sees Health, which names workspaces. */
  operator: boolean;
  topbar: ReactNode;
  onUnauthorized?: () => void;
}

/**
 * The app shell and its views (Tasks 32, 33, 39D, 39E, 43, 45): Models, Drift,
 * Accuracy, Repair, Reprocess jobs, Alerts and Settings, switched in the header.
 * Settings is there only for a role that may read it, Health only for the
 * operator. All views
 * stay mounted so switching keeps their state; only the shown one is
 * visible, and the Reprocess view polls only while it is shown.
 */
function Workspace({ token, role, operator, topbar, onUnauthorized }: WorkspaceProps) {
  const [view, setView] = useState<View>("drift");
  const [form, setForm] = useState<QueryFormState>(initialFormState);
  const [job, setJob] = useState<JobRef | null>(null);
  const [driftLoading, setDriftLoading] = useState(false);
  const [uploading, setUploading] = useState(false);
  const catalog = useCatalog(token, form.modelId, onUnauthorized);

  const pick = (ids: { modelId: string; versionId: string }) => {
    // Another version has other features.
    setForm((f) => ({ ...f, ...ids, features: ids.versionId === f.versionId ? f.features : "" }));
    if (job && (ids.modelId !== form.modelId || ids.versionId !== form.versionId)) setJob(null);
  };

  const settings = canSeeKeys(role);
  const version = catalog.versions?.find((v) => v.id === form.versionId);
  const schema = version?.feature_schema;
  const featureNames = useMemo(() => (schema ? Object.keys(schema).sort() : null), [schema]);

  const viewResults = (j: ReprocessJob) => {
    setForm((f) => ({ ...f, resolution: DEFAULT_JOB_RESOLUTION }));
    setJob((cur) => ({ id: j.id, from: j.from, to: j.to, seq: (cur?.seq ?? 0) + 1 }));
    setView("drift");
  };

  const panel = (v: View, children: ReactNode) => (
    <div role="tabpanel" id={panelId(v)} aria-labelledby={tabId(v)} hidden={view !== v}>
      {children}
    </div>
  );

  return (
    <div className="app">
      <header className="masthead">
        <div className="masthead-row">
          <h1 className="wordmark">Feature Drift</h1>
          <ViewTabs value={view} settings={settings} health={operator} onChange={setView} />
          {topbar}
        </div>
      </header>
      <main className="content">
        <header className="view-head">
          <h2>{VIEW_TEXT[view].title}</h2>
          <p className="lead">{VIEW_TEXT[view].lead}</p>
        </header>
        {view !== "settings" && view !== "health" && (
          <VersionPicker
            modelId={form.modelId}
            versionId={form.versionId}
            catalog={catalog}
            disabled={driftLoading || uploading}
            onChange={pick}
          />
        )}
        {panel(
          "models",
          <ModelsView
            token={token}
            role={role}
            modelId={form.modelId}
            versionId={form.versionId}
            catalog={catalog}
            active={view === "models"}
            onPick={pick}
            onUploading={setUploading}
            onUnauthorized={onUnauthorized}
          />,
        )}
        {panel(
          "drift",
          <DriftQuery
            token={token}
            form={form}
            featureNames={featureNames}
            onFormChange={setForm}
            job={job}
            active={view === "drift"}
            onClearJob={() => setJob(null)}
            onLoadingChange={setDriftLoading}
            onUnauthorized={onUnauthorized}
          />,
        )}
        {panel(
          "accuracy",
          <AccuracyView
            token={token}
            modelId={form.modelId}
            versionId={form.versionId}
            active={view === "accuracy"}
            onRepair={() => setView("repair")}
            onUnauthorized={onUnauthorized}
          />,
        )}
        {panel(
          "repair",
          <RepairView
            token={token}
            role={role}
            modelId={form.modelId}
            versionId={form.versionId}
            catalog={catalog}
            active={view === "repair"}
            onUnauthorized={onUnauthorized}
          />,
        )}
        {panel(
          "reprocess",
          <ReprocessView
            token={token}
            role={role}
            modelId={form.modelId}
            versionId={form.versionId}
            active={view === "reprocess"}
            onViewResults={viewResults}
            onUnauthorized={onUnauthorized}
          />,
        )}
        {panel(
          "alerts",
          <>
            <AlertsView
              token={token}
              role={role}
              versionId={form.versionId}
              models={catalog.models}
              onRepair={(ids) => {
                pick(ids);
                setView("repair");
              }}
              onUnauthorized={onUnauthorized}
            />
            <div className="alert-setup">
              <AlertLimits token={token} role={role} modelId={form.modelId} version={version} active={view === "alerts"} onUnauthorized={onUnauthorized} />
              <AlertEmails token={token} role={role} active={view === "alerts"} onUnauthorized={onUnauthorized} />
            </div>
          </>,
        )}
        {settings &&
          panel(
            "settings",
            <div className="settings">
              <ApiKeys token={token} role={role} version={version} active={view === "settings"} onUnauthorized={onUnauthorized} />
              <Team token={token} role={role} active={view === "settings"} onUnauthorized={onUnauthorized} />
            </div>,
          )}
        {operator && panel("health", <HealthView active={view === "health"} onUnauthorized={onUnauthorized} />)}
      </main>
      <Footer>{TIME_NOTE}</Footer>
    </div>
  );
}
