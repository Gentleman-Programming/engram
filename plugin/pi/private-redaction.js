const PRIVATE_TAG_PATTERN = /<(\/?)private>/gi;

/**
 * Redact explicit private blocks before content leaves the Pi session.
 * This is a convenience convention, not a general-purpose secret scanner.
 * Nested blocks end at the outer closing tag. When an opening tag is left
 * unpaired, everything up to the last closing tag is redacted.
 */
export function redactPrivateTags(value) {
  let result = "", copied = 0, start = 0, end = 0, depth = 0;
  const redactBlock = () => {
    result += `${value.slice(copied, start)}[REDACTED]`;
    copied = end;
  };
  for (const tag of value.matchAll(PRIVATE_TAG_PATTERN)) {
    if (!tag[1]) {
      if (depth++ === 0) start = tag.index;
    } else if (depth > 0) {
      end = tag.index + tag[0].length;
      if (--depth === 0) redactBlock();
    }
  }
  if (depth > 0 && end > start) redactBlock();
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
