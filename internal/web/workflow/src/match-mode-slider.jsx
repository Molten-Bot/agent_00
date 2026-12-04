import React, { useId } from "react";
import { ListCheck, ListChecks } from "lucide-react";

const modes = [
  { value: "all", label: "all rules", Icon: ListChecks },
  { value: "any", label: "any rule", Icon: ListCheck },
];

export function MatchModeSlider({ value, onChange }) {
  const id = useId();
  const index = value === "any" ? 1 : 0;
  const label = modes[index].label;
  return (
    <div className="wf-match-slider">
      <label htmlFor={id}>Match rules</label>
      <input id={id} type="range" min="0" max="1" step="1"
        value={index} title={label} aria-valuetext={label}
        onChange={(event) => onChange(modes[event.target.valueAsNumber].value)} />
      <div className="wf-match-stops" role="group" aria-label="Match modes">
        {modes.map(({ value: mode, label, Icon }, stopIndex) => (
          <button type="button" key={mode} title={label} aria-label={label}
            aria-pressed={index === stopIndex} onClick={() => onChange(mode)}>
            <Icon size={20} aria-hidden="true" />
          </button>
        ))}
      </div>
    </div>
  );
}
