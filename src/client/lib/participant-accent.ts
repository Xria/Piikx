import {
  participantAccentSchema,
  type ParticipantAccent,
} from "../../shared/protocol";

const PARTICIPANT_ACCENT_STORAGE_KEY = "piik:accent:v1";

export function readStoredAccent(): ParticipantAccent | null {
  try {
    const stored = window.localStorage.getItem(PARTICIPANT_ACCENT_STORAGE_KEY);
    if (!stored) {
      return null;
    }
    const parsed = participantAccentSchema.safeParse(Number(stored));
    if (parsed.success) {
      return parsed.data;
    }
    window.localStorage.removeItem(PARTICIPANT_ACCENT_STORAGE_KEY);
  } catch {
    // Restricted storage must not block joining a room.
  }
  return null;
}

export function saveAccent(accent: ParticipantAccent): void {
  try {
    window.localStorage.setItem(PARTICIPANT_ACCENT_STORAGE_KEY, String(accent));
  } catch {
    // The current signaling session can still use the in-memory value.
  }
}
