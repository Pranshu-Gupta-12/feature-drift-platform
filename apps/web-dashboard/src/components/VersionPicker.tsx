import type { Catalog } from "./useCatalog";

interface Props {
  modelId: string;
  versionId: string;
  catalog: Pick<Catalog, "models" | "versions" | "failed">;
  disabled: boolean;
  onChange: (ids: { modelId: string; versionId: string }) => void;
}

/**
 * The model and version, shared by every view (Task 32): picked by name
 * (Task 39E), or by ID, which also works when the lists cannot be loaded.
 */
export function VersionPicker({ modelId, versionId, catalog, disabled, onChange }: Props) {
  const { models, versions, failed } = catalog;
  const known = (list: { id: string }[] | null, id: string) => (list?.some((x) => x.id === id) ? id : "");
  return (
    <div className="version-picker">
      <label>
        Model
        <select value={known(models, modelId)} disabled={disabled || !models?.length} onChange={(e) => onChange({ modelId: e.target.value, versionId: "" })}>
          <option value="">{models?.length === 0 ? "No models yet: add one under Models" : "Choose a model"}</option>
          {models?.map((m) => (
            <option key={m.id} value={m.id}>
              {m.name}
            </option>
          ))}
        </select>
      </label>
      <label>
        Version
        <select value={known(versions, versionId)} disabled={disabled || !versions?.length} onChange={(e) => onChange({ modelId, versionId: e.target.value })}>
          <option value="">{versions?.length === 0 ? "No versions yet: add one under Models" : "Choose a version"}</option>
          {versions?.map((v) => (
            <option key={v.id} value={v.id}>
              {v.status === "deprecated" ? `${v.version_label} (deprecated)` : v.version_label}
            </option>
          ))}
        </select>
      </label>
      {failed && <p className="note">The names could not be loaded. You can still use the IDs.</p>}
      <details>
        <summary>Use IDs instead</summary>
        <div className="version-ids">
          <label>
            Model ID
            <input value={modelId} onChange={(e) => onChange({ modelId: e.target.value, versionId })} disabled={disabled} spellCheck={false} />
          </label>
          <label>
            Model version ID
            <input value={versionId} onChange={(e) => onChange({ modelId, versionId: e.target.value })} disabled={disabled} spellCheck={false} />
          </label>
        </div>
      </details>
    </div>
  );
}
