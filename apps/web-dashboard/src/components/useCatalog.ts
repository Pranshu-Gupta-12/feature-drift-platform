import { useCallback, useEffect, useRef, useState } from "react";
import { fetchModels, fetchVersions, type ApiResult, type Model, type ModelVersion } from "../api/client";
import { byLabel, byName } from "../lib/models";

export interface Catalog {
  /** Null until loaded, and when they could not be. */
  models: Model[] | null;
  /** The chosen model's versions; null until loaded, and when they could not be. */
  versions: ModelVersion[] | null;
  /** True when a list could not be loaded: the IDs still work. */
  failed: boolean;
  added(what: { model: Model } | { modelId: string; version: ModelVersion }): void;
}

/** The workspace's models and the chosen model's versions, by name (Task 39E). */
export function useCatalog(token: string, modelId: string, onUnauthorized?: () => void): Catalog {
  const [models, setModels] = useState<Model[] | null>(null);
  const [versions, setVersions] = useState<{ modelId: string; list: ModelVersion[] } | null>(null);
  const [failed, setFailed] = useState(false);
  const unauthorized = useRef(onUnauthorized);
  unauthorized.current = onUnauthorized;

  const settle = useCallback(<T>(r: ApiResult<T>, use: (data: T) => void) => {
    if (r.kind === "error" && r.status === 401 && unauthorized.current) unauthorized.current();
    else if (r.kind === "ok") use(r.data);
    setFailed(r.kind !== "ok");
  }, []);

  useEffect(() => {
    let live = true;
    void fetchModels(token).then((r) => live && settle(r, setModels));
    return () => {
      live = false;
    };
  }, [token, settle]);

  const known = models?.some((m) => m.id === modelId) ?? false;
  useEffect(() => {
    if (!known) return;
    let live = true;
    void fetchVersions(modelId, token).then((r) => live && settle(r, (list) => setVersions({ modelId, list })));
    return () => {
      live = false;
    };
  }, [known, modelId, token, settle]);

  const added = useCallback((what: { model: Model } | { modelId: string; version: ModelVersion }) => {
    if ("model" in what) setModels((cur) => [...(cur ?? []), what.model].sort(byName));
    else setVersions((cur) => ({ modelId: what.modelId, list: [...(cur?.modelId === what.modelId ? cur.list : []), what.version].sort(byLabel) }));
  }, []);

  return { models, versions: versions?.modelId === modelId ? versions.list : null, failed, added };
}
