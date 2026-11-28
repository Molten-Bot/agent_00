import React, { useId } from "react";
import { GitCommitHorizontal, GitMerge, GitPullRequestArrow } from "lucide-react";

const methods = [
  { value: "squash", label: "Squash", Icon: GitCommitHorizontal },
  { value: "merge", label: "Merge", Icon: GitMerge },
  { value: "rebase", label: "Rebase", Icon: GitPullRequestArrow },
];

export function MergeMethodSlider({ value, onChange }) {
  const id = useId();
  const index = Math.max(0, methods.findIndex((method) => method.value === value));
  return (
    <div className="wf-merge-slider">
      <label htmlFor={id}>Merge method</label>
      <input id={id} type="range" min="0" max={methods.length - 1} step="1"
        value={index} aria-valuetext={methods[index].label}
        onChange={(event) => onChange(methods[Number(event.target.value)].value)} />
      <div className="wf-merge-stops" role="group" aria-label="Merge methods">
        {methods.map(({ value, label, Icon }, stopIndex) => (
          <button type="button" key={value} aria-pressed={index === stopIndex} onClick={() => onChange(value)}>
            <Icon size={18} aria-hidden="true" />
            {label}
          </button>
        ))}
      </div>
    </div>
  );
}
