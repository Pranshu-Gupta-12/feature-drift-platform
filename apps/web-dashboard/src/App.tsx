import { useEffect, useMemo, useState, type ReactNode } from "react";
import type { ReprocessJob } from "./api/client";
import { fetchSession, signOut, type SessionInfo } from "./api/session";
import { AccuracyView } from "./components/AccuracyView";
import { AlertsView } from "./components/AlertsView";
import { DriftQuery, type JobRef } from "./components/DriftQuery";
import { DriftArt } from "./components/DriftArt";
import { Footer } from "./components/Footer";
import { ModelsView } from "./components/ModelsView";
import { RepairView } from "./components/RepairView";
import { ReprocessView } from "./components/ReprocessView";
import { SessionBar } from "./components/SessionBar";
import { SignInScreen } from "./components/SignInScreen";
import { useCatalog } from "./components/useCatalog";
import { signInReason } from "./lib/signin";
import { VersionPicker } from "./components/VersionPicker";
import { panelId, tabId, ViewTabs, type View } from "./components/ViewTabs";
import { DEFAULT_JOB_RESOLUTION, initialFormState, type QueryFormState } from "./lib/query";

/**
 * Minimal drift dashboard (EDD §33, ADR-0004): one query against
 * GET /v1/models/{id}/versions/{version_id}/drift and one chart per series.
 * Task 32 (ADR-0022) adds a second view, Reprocess jobs, switched by tabs;
 * the model and version IDs are shared by the views. Task 33 (ADR-0023)
 * adds a third, Alerts; Task 39D (ADR-0032) Accuracy and the results
 * download; Task 39E (ADR-0033) Models, and picking a model by its name;
 * Task 43 (ADR-0035) Repair.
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
      topbar={<SessionBar info={session.info} busy={busy} onSignOut={() => void doSignOut()} />}
      onUnauthorized={() => setSession({ kind: "signed-out" })}
    />
  );
}

const VIEW_TEXT: Record<View, { title: string; lead: string }> = {
  models: { title: "Models", lead: "Add your model, show what normal data looks like, then upload new data to compare. Your model runs in your own system; only its inputs and answers come here." },
  drift: { title: "Drift", lead: "How far each feature has moved from its baseline, per 5-minute window or per day." },
  accuracy: { title: "Accuracy", lead: "How good the predictions were, day by day, once the true outcomes are known." },
  repair: { title: "Repair", lead: "When a model gets worse, train a new one on your recent data and test both on the same rows. You decide; nothing is switched for you." },
  reprocess: { title: "Reprocess jobs", lead: "Recompute past days against another baseline. Results stay apart from the live series." },
  alerts: { title: "Alerts", lead: "Breaches of your alert rules. Acknowledge what you are handling; resolve what is fixed." },
};

interface WorkspaceProps {
  token: string;
  role: string | undefined;
  topbar: ReactNode;
  onUnauthorized?: () => void;
}

/**
 * The app shell and its views (Tasks 32, 33, 39D, 39E, 43): Models, Drift,
 * Accuracy, Repair, Reprocess jobs and Alerts, switched in the header. All views
 * stay mounted so switching keeps their state; only the shown one is
 * visible, and the Reprocess view polls only while it is shown.
 */
function Workspace({ token, role, topbar, onUnauthorized }: WorkspaceProps) {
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

  const schema = catalog.versions?.find((v) => v.id === form.versionId)?.feature_schema;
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
          <ViewTabs value={view} onChange={setView} />
          {topbar}
        </div>
      </header>
      <div className="banner">
        <DriftArt />
      </div>
      <main className="content">
        <header className="view-head">
          <h2>{VIEW_TEXT[view].title}</h2>
          <p className="lead">{VIEW_TEXT[view].lead}</p>
        </header>
        <VersionPicker
          modelId={form.modelId}
          versionId={form.versionId}
          catalog={catalog}
          disabled={driftLoading || uploading}
          onChange={pick}
        />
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
          <AlertsView
            token={token}
            role={role}
            versionId={form.versionId}
            onRepair={(ids) => {
              pick(ids);
              setView("repair");
            }}
            onUnauthorized={onUnauthorized}
          />,
        )}
      </main>
      <Footer>All times are in UTC.</Footer>
    </div>
  );
}
