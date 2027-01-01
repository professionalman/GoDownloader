import { useId } from 'react';

interface SettingSwitchProps {
  label: string;
  hint: string;
  checked: boolean;
  disabled?: boolean;
  onChange: (checked: boolean) => void;
}

/** A setting that is either on or off, with an explanation below its name. */
export function SettingSwitch({ label, hint, checked, disabled, onChange }: SettingSwitchProps) {
  const hintId = useId();

  return (
    <label className="flex items-start gap-3 cursor-pointer">
      <input
        type="checkbox"
        aria-label={label}
        aria-describedby={hintId}
        checked={checked}
        disabled={disabled}
        onChange={(event) => onChange(event.target.checked)}
        className="mt-0.5 size-4 shrink-0 rounded border-border text-primary focus:ring-primary disabled:opacity-50"
      />
      <div className="space-y-0.5">
        <span className="text-sm font-medium text-foreground">{label}</span>
        <p id={hintId} className="text-xs text-muted-foreground">{hint}</p>
      </div>
    </label>
  );
}
