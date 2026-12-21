import { useEffect, useState } from "react";

// Keep the table's preferences when Overview unmounts without keeping its
// status queries and visualisation running in the background.
export function useTaskPreference<T>(
  key: string,
  fallback: T,
  valid: (value: T) => boolean,
) {
  const [value, setValue] = useState<T>(() => {
    try {
      const saved = JSON.parse(localStorage.getItem(key) ?? "null");
      if (saved && valid(saved)) return saved;
    } catch {
      // Ignore malformed settings and unavailable storage.
    }
    return fallback;
  });
  useEffect(() => {
    try {
      localStorage.setItem(key, JSON.stringify(value));
    } catch {
      // The current view still works without persistence.
    }
  }, [key, value]);
  return [value, setValue] as const;
}
