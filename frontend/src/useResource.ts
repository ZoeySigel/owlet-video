import { useCallback, useEffect, useState, type SetStateAction } from "react";
import { cachedPublic, readResource } from "./api";
import { errorMessage } from "./ui";

function initial<T>(path: string | null) {
  const data = cachedPublic<T>(path);
  return { path, data, error: "", loading: !!path && data === null };
}

export function useResource<T>(path: string | null) {
  const [state, setState] = useState(() => initial<T>(path));
  const [retry, setRetry] = useState<{ path: string | null } | null>(null);
  const reload = useCallback(() => setRetry({ path }), [path]);
  const setData = useCallback((change: SetStateAction<T | null>) => {
    setState((old) => {
      if (old.path !== path) return old;
      const data = typeof change === "function"
        ? (change as (value: T | null) => T | null)(old.data)
        : change;
      return { ...old, data };
    });
  }, [path]);

  useEffect(() => {
    setState(initial<T>(path));
    if (!path) return;
    const controller = new AbortController();
    const { signal } = controller;
    void readResource<T>(path, retry?.path === path, signal).then(
      (data) => {
        if (!signal.aborted) setState({ path, data, loading: false, error: "" });
      },
      (error) => {
        if (!signal.aborted) setState({ path, data: null, loading: false, error: errorMessage(error) });
      },
    );
    return () => controller.abort();
  }, [path, retry]);

  // Effects run after render. Never show the previous resource under a new
  // route, including when switching management tabs or picking a contact.
  const current = state.path === path ? state : initial<T>(path);
  return { data: current.data, error: current.error, loading: current.loading, reload, setData };
}
