import { useSyncExternalStore } from "react";
import { CHAT_HISTORY_LIMIT, RoomInteractionSession } from "../../lib/room-interactions";
import { downloadChatTranscript } from "../../lib/room-chat-export";
import { useCopy } from "../../ui/copy";
import { Btn } from "./primitives";
import { Tooltip } from "./Tooltip";

export function RoomChatSettings({ session }: { session: RoomInteractionSession }) {
  const { messages } = useSyncExternalStore(session.subscribe, session.getSnapshot);
  const { t, vis } = useCopy();
  return <div className="lr-floating-scroll lr-interaction-settings lr-chat-settings">
    <div className="lr-chat-export">
      {!vis && <p>{t("interaction.ephemeral")}</p>}
      <Tooltip kind="hint-chat-export" text={vis ? undefined : t("interaction.exportLimit", { count: String(CHAT_HISTORY_LIMIT) })}>
      <Btn icon="save" title="interaction.export" cap="interaction.export" disabled={!messages.length}
        onClick={() => downloadChatTranscript(messages)} />
      </Tooltip>
    </div>
  </div>;
}
