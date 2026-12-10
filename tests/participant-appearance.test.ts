import { createElement, Fragment } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";

import { PawnSvg } from "../src/client/components/living/Pawn";
import { ParticipantAccentsProvider } from "../src/client/components/living/participant-appearance";
import { participantColor } from "../src/client/components/living/participant-color";

describe("participant accent rendering", () => {
  it("draws one identity's chosen accent in every pawn and keeps the automatic hue elsewhere", () => {
    const html = renderToStaticMarkup(createElement(ParticipantAccentsProvider, {
      accents: new Map([["peer-a", 215]]),
      children: createElement(Fragment, null,
        createElement(PawnSvg, { key: "a", identity: "peer-a" }),
        createElement(PawnSvg, { key: "b", identity: "peer-b" }),
      ),
    }));

    expect(html).toContain(`fill="${participantColor("peer-a", 215)}"`);
    expect(html).toContain(`fill="${participantColor("peer-b")}"`);
    expect(participantColor("peer-a", 215)).not.toBe(participantColor("peer-b"));
  });

  it("keeps an explicit preview colour over the room accent", () => {
    const html = renderToStaticMarkup(createElement(ParticipantAccentsProvider, {
      accents: new Map([["peer-a", 215]]),
      children: createElement(PawnSvg, { identity: "peer-a", color: "var(--you)" }),
    }));

    expect(html).toContain('fill="var(--you)"');
  });
});
