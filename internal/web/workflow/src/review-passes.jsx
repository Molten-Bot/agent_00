import React, { useId } from "react";
import { Signal, SignalHigh, SignalLow, SignalMedium, SignalZero } from "lucide-react";

const workflowPresets = [
  { count: 0, Icon: SignalZero },
  { count: 1, Icon: SignalLow },
  { count: 2, Icon: SignalMedium },
  { count: 4, Icon: SignalHigh },
  { count: 8, Icon: Signal },
];
const defaultPresets = [...workflowPresets.slice(1), { count: 10, Icon: Signal }];

export function ReviewPasses({ value, onChange, isDefault = false, disabled = false }) {
  const id = useId();
  const presets = isDefault ? defaultPresets : workflowPresets;
  const index = presets.reduce((best, { count }, i) =>
    Math.abs(count - value) < Math.abs(presets[best].count - value) ? i : best, 0);
  const savedValue = !isDefault && presets[index].count !== value;
  const label = value === 0 ? "Inherit default" : `${value} ${value === 1 ? "pass" : "passes"}`;
  return (
    <div className="wf-review-slider">
      <label htmlFor={id}>{isDefault ? "Default Review passes" : "Review passes"}</label>
      {isDefault && <output htmlFor={id}>{label}</output>}
      <input id={id} type="range" min={isDefault ? 1 : 0} max={isDefault ? 10 : presets.length - 1} step="1"
        value={isDefault ? value : index} title={label} disabled={disabled}
        aria-valuetext={savedValue ? `${label}, saved value; choose a preset to change` : label}
        onChange={(event) => {
          const next = Number(event.target.value);
          onChange(isDefault ? next : presets[next].count);
        }} />
      <div className="wf-review-stops" role="group" aria-label="Review pass presets">
        {presets.map(({ count, Icon }) => {
          const name = `${count} ${count === 1 ? "pass" : "passes"}`;
          return (
            <button type="button" key={count} aria-label={name} title={name}
              aria-pressed={value === count} disabled={disabled} onClick={() => onChange(count)}>
              <Icon size={20} aria-hidden="true" />
              {isDefault && <span>{count}</span>}
            </button>
          );
        })}
      </div>
    </div>
  );
}
