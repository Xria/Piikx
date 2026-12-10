import { useId, useRef, useState } from "react";
import { useCopy } from "../../ui/copy";
import { Glyph } from "../../ui/icons";
import { PARTICIPANT_ACCENT_CHOICES, participantColor } from "./participant-color";
import { useAnchoredPopover } from "./use-anchored-popover";
import "./participant-accent.css";

/** The name tag's colour dot; the native popover keeps the row from reflowing. */
export function ParticipantAccentPicker({ identity, accent, onChange }: {
  identity: string;
  accent: number | null;
  onChange: (accent: number) => void;
}) {
  const { t, vis } = useCopy();
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const [open, setOpen] = useState(false);
  useAnchoredPopover(trigger, panel, { side: "below", align: "center" });
  return <>
    <button ref={trigger} type="button" popoverTarget={id} className="lr-name-color"
      aria-label={t("common.accent")} aria-haspopup="dialog" aria-expanded={open} aria-controls={id}>
      <i aria-hidden="true" style={{ backgroundColor: participantColor(identity, accent) }} />
    </button>
    <div ref={panel} id={id} popover="auto" role="dialog" aria-label={t("common.accent")}
      className="lr-floating-surface lr-accent-palette"
      onToggle={event => setOpen(event.newState === "open")}>
      {vis ? null : <b>{t("common.accent")}</b>}
      <div className="lr-accent-swatches" role="group" aria-label={t("common.accent")}>
        {PARTICIPANT_ACCENT_CHOICES.map(choice => <button key={choice.hue} type="button"
          className="lr-accent-swatch"
          style={{ backgroundColor: participantColor(identity, choice.hue) }}
          aria-label={t(`accent.${choice.id}`)}
          aria-pressed={accent === choice.hue}
          onClick={() => onChange(choice.hue)}>
          {accent === choice.hue ? <Glyph name="check" size={14} /> : null}
        </button>)}
      </div>
    </div>
  </>;
}
