export function formatUtc8Iso(input: Date | number = Date.now()): string {
  const epochMs = typeof input === "number" ? input : input.getTime();
  return new Date(epochMs + 8 * 3_600_000).toISOString().slice(0, -1) + "+08:00";
}

export function formatUtc8FilenameStamp(input?: Date | number): string {
  return formatUtc8Iso(input).replace(/[:.]/g, "-");
}
