import type { ReactNode } from "react";

export function Metric({ title, value, detail }: { title: string; value: ReactNode; detail?: ReactNode }) {
  return <div className="mon-metric">
    <dt>{title}</dt>
    <dd>{value}</dd>
    {detail && <dd className="mon-meta">{detail}</dd>}
  </div>;
}
