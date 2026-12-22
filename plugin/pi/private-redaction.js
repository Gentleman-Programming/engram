const PRIVATE_TAG_PATTERN = /<(\/?)private>/gi;

/**
 * Redact explicit private blocks before content leaves the Pi session.
 * This is a convenience convention, not a general-purpose secret scanner.
 * Nested blocks end at their outer closing tag. A loose opening tag redacts
 * through the next closing tag only, so later public text is kept.
 */
export function redactPrivateTags(value) {
  const open = [], blocks = [];
  let first = -1;
  for (const tag of value.matchAll(PRIVATE_TAG_PATTERN)) {
    if (!tag[1]) {
      open.push(tag.index);
      if (first < 0) first = tag.index;
      continue;
    }
    if (open.length === 0) continue;
    let start = open.pop();
    if (first >= 0) start = first;
    first = -1;
    while (blocks.length > 0 && blocks[blocks.length - 1][1] > start) start = Math.min(start, blocks.pop()[0]);
    blocks.push([start, tag.index + tag[0].length]);
  }
  let result = "", copied = 0;
  for (const [start, end] of blocks) {
    result += value.slice(copied, start) + "[REDACTED]";
    copied = end;
  }
  return result + value.slice(copied);
}

/**
 * Redact private blocks in a relative URL path, including decoded query values.
 */
export function redactUrlPath(path) {
  const redactedPath = redactPrivateTags(path);
  try {
    const url = new URL(redactedPath, "http://engram.local");
    const redactedParams = new URLSearchParams();
    for (const [key, value] of url.searchParams.entries()) {
      redactedParams.append(key, redactPrivateTags(value));
    }
    const query = redactedParams.toString();
    return `${url.pathname}${query ? `?${query}` : ""}${url.hash}`;
  } catch {
    return redactedPath;
  }
}

/**
 * Recursively redact strings in payloads sent to Engram.
 * Preserves object/array shape and leaves non-string primitives unchanged.
 */
export function redactValue(value) {
  if (typeof value === "string") return redactPrivateTags(value);
  if (Array.isArray(value)) return value.map((entry) => redactValue(entry));
  if (value && typeof value === "object") {
    const redacted = {};
    for (const [key, entry] of Object.entries(value)) {
      redacted[key] = redactValue(entry);
    }
    return redacted;
  }
  return value;
}
