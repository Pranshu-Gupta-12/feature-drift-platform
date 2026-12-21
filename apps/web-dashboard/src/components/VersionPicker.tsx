interface Props {
  modelId: string;
  versionId: string;
  disabled: boolean;
  onChange: (ids: { modelId: string; versionId: string }) => void;
}

/** The model and version IDs, shared by both views (Task 32). */
export function VersionPicker({ modelId, versionId, disabled, onChange }: Props) {
  return (
    <div className="version-picker">
      <label>
        Model ID
        <input value={modelId} onChange={(e) => onChange({ modelId: e.target.value, versionId })} disabled={disabled} spellCheck={false} />
      </label>
      <label>
        Model version ID
        <input value={versionId} onChange={(e) => onChange({ modelId, versionId: e.target.value })} disabled={disabled} spellCheck={false} />
      </label>
    </div>
  );
}
