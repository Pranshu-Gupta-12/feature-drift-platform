import { useEffect, useState } from "react";
import type { ReprocessJob } from "./api/client";
import { fetchSession, signOut, type SessionInfo } from "./api/session";
import { AlertsView } from "./components/AlertsView";
import { DevTokenInput } from "./components/DevTokenInput";
import { DriftQuery, type JobRef } from "./components/DriftQuery";
import { ReprocessView } from "./components/ReprocessView";
import { SessionBar } from "./components/SessionBar";
import { VersionPicker } from "./components/VersionPicker";
import { panelId, tabId, ViewTabs, type View } from "./components/ViewTabs";
import { DEFAULT_JOB_RESOLUTION, initialFormState, type QueryFormState } from "./lib/query";

/**
 * Minimal drift dashboard (EDD §33, ADR-0004): one query against
 * GET /v1/models/{id}/versions/{version_id}/drift and one chart per series.
 * Task 32 (ADR-0022) adds a second view, Reprocess jobs, switched by tabs;
 * the model and version IDs are shared by the views. Task 33 (ADR-0023)
 * adds a third, Alerts.
 *
 * Authentication:
 * - Production: the API Gateway's browser login (Task 24, ADR-0014). The
 *   page and the API share one origin; the session is an HttpOnly cookie the
 *   dashboard never sees, sent with every /v1 call. Sign in is a link to
 *   /auth/login; sign out posts to /auth/logout and then goes to the
 *   provider's end-session URL.
 * - Development only: a bearer token can be pasted (memory only). Vite
 *   replaces import.meta.env.DEV with false in a production build, so that
 *   branch and the token input are removed from it.
 */
export function App({ navigate = (url: string) => window.location.assign(url) }: { navigate?: (url: string) => void }) {
  // Read at render time (not module load) so tests can stub it.
  const dev = import.meta.env.DEV;
  if (!dev) {
    return <SignedInApp navigate={navigate} />;
  }
  return <DevApp />;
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

  return (
    <main>
      <h1>Feature drift</h1>
      {session.kind === "checking" && (
        <p role="status" className="status">
          Checking your session…
        </p>
      )}
      {session.kind === "unavailable" && (
        <p role="alert" className="status error">
          Sign-in is unavailable. Try again later.
        </p>
      )}
      {session.kind === "signed-out" && <SessionBar info={null} busy={false} onSignOut={() => undefined} />}
      {session.kind === "signed-in" && (
        <>
          <SessionBar info={session.info} busy={busy} onSignOut={() => void doSignOut()} />
          <Workspace token="" role={session.info.role} onUnauthorized={() => setSession({ kind: "signed-out" })} />
        </>
      )}
    </main>
  );
}

function DevApp() {
  const [token, setToken] = useState("");
  return (
    <main>
      <h1>Feature drift</h1>
      <DevTokenInput token={token} onChange={setToken} />
      <Workspace token={token} role={undefined} />
    </main>
  );
}

/**
 * The views (Task 32, Task 33): Drift, Reprocess jobs and Alerts. All stay mounted so
 * switching tabs keeps their state; only the shown one is visible, and the
 * Reprocess view polls only while it is shown.
 */
function Workspace({ token, role, onUnauthorized }: { token: string; role: string | undefined; onUnauthorized?: () => void }) {
  const [view, setView] = useState<View>("drift");
  const [form, setForm] = useState<QueryFormState>(initialFormState);
  const [job, setJob] = useState<JobRef | null>(null);
  const [driftLoading, setDriftLoading] = useState(false);

  const viewResults = (j: ReprocessJob) => {
    setForm((f) => ({ ...f, resolution: DEFAULT_JOB_RESOLUTION }));
    setJob((cur) => ({ id: j.id, from: j.from, to: j.to, seq: (cur?.seq ?? 0) + 1 }));
    setView("drift");
  };

  return (
    <>
      <ViewTabs value={view} onChange={setView} />
      <VersionPicker
        modelId={form.modelId}
        versionId={form.versionId}
        disabled={driftLoading}
        onChange={(ids) => {
          setForm((f) => ({ ...f, ...ids }));
          if (job && (ids.modelId !== form.modelId || ids.versionId !== form.versionId)) setJob(null);
        }}
      />
      <div role="tabpanel" id={panelId("drift")} aria-labelledby={tabId("drift")} hidden={view !== "drift"}>
        <DriftQuery
          token={token}
          form={form}
          onFormChange={setForm}
          job={job}
          onClearJob={() => setJob(null)}
          onLoadingChange={setDriftLoading}
          onUnauthorized={onUnauthorized}
        />
      </div>
      <div role="tabpanel" id={panelId("reprocess")} aria-labelledby={tabId("reprocess")} hidden={view !== "reprocess"}>
        <ReprocessView
          token={token}
          role={role}
          modelId={form.modelId}
          versionId={form.versionId}
          active={view === "reprocess"}
          onViewResults={viewResults}
          onUnauthorized={onUnauthorized}
        />
      </div>
      <div role="tabpanel" id={panelId("alerts")} aria-labelledby={tabId("alerts")} hidden={view !== "alerts"}>
        <AlertsView token={token} role={role} versionId={form.versionId} onUnauthorized={onUnauthorized} />
      </div>
    </>
  );
}
