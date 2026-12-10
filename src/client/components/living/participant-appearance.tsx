// Chosen participant accents for the room, keyed by the identity each surface
// renders. Presence owns the value; this only carries it to every pawn so the
// couch, chat and topology never disagree about one person's colour.
import { createContext, useContext, type ReactNode } from "react";
import { participantColor } from "./participant-color";

const ParticipantAccents = createContext<ReadonlyMap<string, number> | null>(null);

export function ParticipantAccentsProvider({ accents, children }: {
  accents: ReadonlyMap<string, number>;
  children: ReactNode;
}) {
  return <ParticipantAccents.Provider value={accents}>{children}</ParticipantAccents.Provider>;
}

/** The identity's pawn colour: its chosen accent, or the automatic identity hue. */
export function useParticipantColor(identity: string | undefined, fallback: string): string {
  const accents = useContext(ParticipantAccents);
  if (!identity) return fallback;
  return participantColor(identity, accents?.get(identity) ?? null);
}
