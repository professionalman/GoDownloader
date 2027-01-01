import { useId } from 'react';
import { cx, DAY_NAMES } from '../downloadUi';
import type { DownloadHours } from '../types';
import { SettingSwitch } from './SettingSwitch';

/** Monday first, in the numbers of Date.getDay(). */
const WEEK = [1, 2, 3, 4, 5, 6, 0];

const labelClass = 'block space-y-1.5 text-xs font-medium text-muted-foreground';
const inputClass = 'h-9 w-full rounded-md border border-border bg-surface-2 px-3 text-sm text-foreground outline-none focus:border-primary disabled:cursor-not-allowed disabled:opacity-55';

interface DownloadTimesProps {
  hours: DownloadHours;
  savedHours: DownloadHours;
  disabled: boolean;
  onChange: (hours: DownloadHours) => void;
}

/** Settings > General: the times at which downloads may run. */
export function DownloadTimes({ hours, savedHours, disabled, onChange }: DownloadTimesProps) {
  const nextDayId = useId();
  const endsNextDay = hours.from !== '' && hours.to !== '' && hours.to <= hours.from;

  const toggleDay = (day: number) => {
    const days = hours.days.includes(day) ? hours.days.filter((other) => other !== day) : [...hours.days, day].sort();
    onChange({ ...hours, days });
  };

  return (
    <div className="space-y-3">
      {/* Times that are not shown must not keep changes that nobody sees. */}
      <SettingSwitch
        label="Download only at certain times"
        hint="Outside of these times, downloads wait, and running ones stop and continue the next time. Start now lets a single download ignore them."
        checked={hours.enabled}
        disabled={disabled}
        onChange={(enabled) => onChange({ ...savedHours, enabled })}
      />

      {hours.enabled && (
        <div className="space-y-3 pl-7">
          <div className="grid grid-cols-2 gap-3">
            <label className={labelClass}>
              <span>From</span>
              <input
                type="time"
                className={inputClass}
                value={hours.from}
                onChange={(event) => onChange({ ...hours, from: event.target.value })}
                disabled={disabled}
              />
            </label>
            <div className="space-y-1.5">
              <label className={labelClass}>
                <span>To</span>
                <input
                  type="time"
                  className={inputClass}
                  value={hours.to}
                  onChange={(event) => onChange({ ...hours, to: event.target.value })}
                  disabled={disabled}
                  aria-describedby={endsNextDay ? nextDayId : undefined}
                />
              </label>
              {endsNextDay && <p id={nextDayId} className="text-xs text-muted-foreground">Ends on the next day.</p>}
            </div>
          </div>

          <fieldset className="space-y-1.5" disabled={disabled}>
            <legend className="text-xs font-medium text-muted-foreground">Begins on</legend>
            <div className="grid grid-cols-7 gap-1.5">
              {WEEK.map((day) => (
                <button
                  key={day}
                  type="button"
                  onClick={() => toggleDay(day)}
                  aria-label={DAY_NAMES[day]}
                  aria-pressed={hours.days.includes(day)}
                  className={cx(
                    'h-8 rounded-md border text-xs transition-colors disabled:opacity-55',
                    hours.days.includes(day)
                      ? 'border-primary/40 bg-primary/15 font-medium text-foreground'
                      : 'border-border bg-surface text-muted-foreground hover:text-foreground',
                  )}
                >
                  {DAY_NAMES[day].slice(0, 3)}
                </button>
              ))}
            </div>
          </fieldset>
        </div>
      )}
    </div>
  );
}
