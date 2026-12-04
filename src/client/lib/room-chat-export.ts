import { downloadBlob } from "./download";
import type { RoomInteraction } from "./room-interactions";
import { formatUtc8FilenameStamp, formatUtc8Iso } from "./utc8";

/** Export received text only: no invite, peer IDs, reactions or pending sends. */
export function formatChatTranscript(messages: readonly RoomInteraction[]): string {
  const lines = messages.flatMap(message => message.payload.kind === "chat"
    ? [`[${formatUtc8Iso(message.occurredAt)}] ${message.sender.displayName}`, message.payload.text, ""]
    : []);
  // Explicit UTF-8 signature and CRLF also work in older Windows text viewers.
  return "\uFEFFPiik chat\r\n\r\n" + lines.join("\r\n");
}

export function downloadChatTranscript(messages: readonly RoomInteraction[]): void {
  downloadBlob(new Blob([formatChatTranscript(messages)], { type: "text/plain;charset=utf-8" }),
    `piik-chat-${formatUtc8FilenameStamp()}.txt`);
}
