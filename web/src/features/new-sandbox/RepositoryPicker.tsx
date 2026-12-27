import { useProtectedRead } from '../auth/useProtectedRead';
import { isAuthInterruption } from '../auth/authOutcome';
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Badge,
  Button,
  Combobox,
  Group,
  Input,
  Loader,
  Stack,
  Text,
  useCombobox,
} from "@mantine/core";
import { api, APIError, type Repository, type RepositorySource } from "../../api";
import { technicalText } from "../../ui/Input";
import {
  incompleteSourcesText,
  RepositorySourceIcon,
  repositorySourceName,
} from "./RepositorySource";

const requestTimeout = 5_000;
type ListRequest = {
  generation: number;
  query: string;
  page: number;
  controller: AbortController;
  timer: number;
  reason: "active" | "superseded" | "closed" | "timeout";
};
type ListSnapshot = {
  status: "idle" | "loading" | "success" | "error";
  items: Repository[];
  nextPage: number | null;
  failedPage: number | null;
  // Sources V1 could not read in full for the latest page.
  incomplete?: RepositorySource[];
};
type LookupSession = {
  generation: number;
  controller: AbortController;
  controllers: Set<AbortController>;
  timers: Set<number>;
};

const emptySnapshot = (): ListSnapshot => ({
  status: "idle",
  items: [],
  nextPage: null,
  failedPage: null,
});

export function RepositoryPicker({
  value,
  recentIDs,
  recentRepositories,
  enabled,
  opened,
  onChange,
  onValidityChange,
  onSelectedRepositoryChange,
  variant,
  onQueryChange,
}: {
  value: string;
  recentIDs: string[];
  recentRepositories?: Repository[];
  enabled: boolean;
  opened: boolean;
  onChange: (id: string, repository?: Repository) => void;
  onValidityChange?: (valid: boolean) => void;
  onSelectedRepositoryChange?: (repository?: Repository) => void;
  variant?: "design";
  onQueryChange?: (query: string) => void;
}) {
  const store = useCombobox({
    onDropdownClose: () => store.resetSelectedOption(),
  });
  const [input, setInput] = useState("");
  const [active, setActive] = useState(-1);
  const query = input.trim();
  const [snapshot, setSnapshot] = useState<ListSnapshot>(emptySnapshot);
  const [recent, setRecent] = useState<Repository[]>([]);
  const [selected, setSelected] = useState<Repository>();
  const [selectedLookupFailed, setSelectedLookupFailed] = useState(false);
  const [loading, setLoading] = useState(false);
  const mounted = useRef(true);
  const enabledRef = useRef(enabled);
  const openedRef = useRef(opened);
  const valueRef = useRef(value);
  const selectedRef = useRef<Repository | undefined>(undefined);
  const listGeneration = useRef(0);
  const listRequest = useRef<ListRequest | null>(null);
  const debounceTimer = useRef<number | null>(null);
  const loadingRef = useRef(false);
  const listCache = useRef(new Map<string, ListSnapshot>());
  const resolvedRepositories = useRef(new Map<string, Repository>());
  const listSessionActive = useRef(false);
  const lastHandledQuery = useRef("");
  const lookupGeneration = useRef(0);
  const lookupSession = useRef<LookupSession | null>(null);
  const callbacks = useRef({ onValidityChange, onSelectedRepositoryChange });
  enabledRef.current = enabled;
  openedRef.current = opened;
  valueRef.current = value;
  selectedRef.current = selected;
  callbacks.current = { onValidityChange, onSelectedRepositoryChange };

  const cancelList = useCallback(
    (reason: ListRequest["reason"], updateUI = true) => {
      listGeneration.current++;
      if (debounceTimer.current !== null) {
        window.clearTimeout(debounceTimer.current);
        debounceTimer.current = null;
      }
      const active = listRequest.current;
      if (active) {
        active.reason = reason;
        window.clearTimeout(active.timer);
        active.controller.abort();
        listRequest.current = null;
        if (reason === "superseded" && active.query === "") {
          const interrupted = {
            ...(listCache.current.get("") ?? emptySnapshot()),
            status: "error" as const,
            failedPage: active.page,
          };
          listCache.current.set("", interrupted);
        }
      }
      loadingRef.current = false;
      if (updateUI && mounted.current) setLoading(false);
    },
    [],
  );

  const showSnapshot = useCallback((next: ListSnapshot) => {
    if (mounted.current) setSnapshot(next);
  }, []);

  const search = useCallback(
    (searchQuery: string, page = 1, append = false) => {
      if (!openedRef.current || !enabledRef.current || loadingRef.current)
        return;
      cancelList("superseded");
      const currentGeneration = ++listGeneration.current;
      const controller = new AbortController();
      const active: ListRequest = {
        generation: currentGeneration,
        query: searchQuery,
        page,
        controller,
        timer: 0,
        reason: "active",
      };
      active.timer = window.setTimeout(() => {
        active.reason = "timeout";
        controller.abort();
        if (
          listGeneration.current !== currentGeneration ||
          listRequest.current !== active ||
          !mounted.current
        )
          return;
        const current = listCache.current.get(searchQuery) ?? emptySnapshot();
        const failed = {
          ...current,
          status: "error" as const,
          failedPage: page,
        };
        listCache.current.set(searchQuery, failed);
        listGeneration.current++;
        listRequest.current = null;
        loadingRef.current = false;
        setLoading(false);
        showSnapshot(failed);
      }, requestTimeout);
      listRequest.current = active;
      loadingRef.current = true;
      setLoading(true);
      const before = listCache.current.get(searchQuery) ?? emptySnapshot();
      const pending = {
        ...before,
        status: "loading" as const,
        failedPage: null,
      };
      listCache.current.set(searchQuery, pending);
      showSnapshot(pending);
      void api
        .repositories(searchQuery, page, 20, controller.signal)
        .then((result) => {
          if (
            listGeneration.current !== currentGeneration ||
            listRequest.current !== active ||
            !mounted.current
          )
            return;
          // List, search and order come from V1 only; no local re-ranking.
          const page = result.repositories ?? [];
          for (const repository of page)
            resolvedRepositories.current.set(String(repository.id), repository);
          const next = {
            status: "success" as const,
            items: append ? unique([...before.items, ...page]) : page,
            nextPage: result.next_page,
            failedPage: null,
            incomplete: result.incomplete_sources ?? [],
          };
          listCache.current.set(searchQuery, next);
          showSnapshot(next);
        })
        .catch((reason) => {
          if (isAuthInterruption(reason)) return;
          if (
            listGeneration.current !== currentGeneration ||
            listRequest.current !== active ||
            !mounted.current
          )
            return;
          if (active.reason === "superseded" || active.reason === "closed")
            return;
          const failed = {
            ...(listCache.current.get(searchQuery) ?? before),
            status: "error" as const,
            failedPage: page,
          };
          listCache.current.set(searchQuery, failed);
          showSnapshot(failed);
        })
        .finally(() => {
          window.clearTimeout(active.timer);
          if (
            listGeneration.current !== currentGeneration ||
            listRequest.current !== active ||
            !mounted.current
          )
            return;
          listRequest.current = null;
          loadingRef.current = false;
          setLoading(false);
        });
    },
    [cancelList, showSnapshot],
  );

  const scheduleSearch = useCallback(
    (searchQuery: string) => {
      debounceTimer.current = window.setTimeout(() => {
        debounceTimer.current = null;
        search(searchQuery);
      }, 150);
    },
    [search],
  );

  const cancelLookups = useCallback(() => {
    lookupGeneration.current++;
    const session = lookupSession.current;
    if (!session) return;
    session.controller.abort();
    for (const controller of session.controllers) controller.abort();
    for (const timer of session.timers) window.clearTimeout(timer);
    session.controllers.clear();
    session.timers.clear();
    lookupSession.current = null;
  }, []);

  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      listSessionActive.current = false;
      cancelList("closed", false);
      cancelLookups();
    };
  }, [cancelList, cancelLookups]);

  useProtectedRead(() => {
    if (opened && enabled && listSessionActive.current) scheduleSearch(query);
    return () => cancelList('superseded');
  }, [opened, enabled]);

  useEffect(() => {
    const active = opened && enabled;
    if (!active) {
      listSessionActive.current = false;
      cancelList("closed");
      setInput("");
      listCache.current.clear();
      showSnapshot(emptySnapshot());
      return;
    }
    if (listSessionActive.current) return;
    listSessionActive.current = true;
    cancelList("superseded");
    listCache.current.clear();
    setInput("");
    lastHandledQuery.current = "";
    const initial = emptySnapshot();
    listCache.current.set("", initial);
    showSnapshot(initial);
    scheduleSearch("");
  }, [opened, enabled, cancelList, scheduleSearch, showSnapshot]);

  useEffect(() => {
    if (
      !opened ||
      !enabled ||
      !listSessionActive.current ||
      query === lastHandledQuery.current
    )
      return;
    lastHandledQuery.current = query;
    cancelList("superseded");
    if (!query) {
      const initial = listCache.current.get("") ?? emptySnapshot();
      showSnapshot(initial);
      if (initial.status === "idle") scheduleSearch("");
      return;
    }
    const cached = listCache.current.get(query) ?? emptySnapshot();
    listCache.current.set(query, cached);
    showSnapshot(cached);
    scheduleSearch(query);
  }, [query, opened, enabled, cancelList, scheduleSearch, showSnapshot]);

  useProtectedRead(() => {
    cancelLookups();
    setRecent([]);
    setSelectedLookupFailed(false);
    if (!opened || !enabled) {
      if (!enabled) resolvedRepositories.current.clear();
      setSelected(undefined);
      callbacks.current.onSelectedRepositoryChange?.(undefined);
      callbacks.current.onValidityChange?.(!value);
      return;
    }
    const generation = ++lookupGeneration.current;
    const session: LookupSession = {
      generation,
      controller: new AbortController(),
      controllers: new Set(),
      timers: new Set(),
    };
    lookupSession.current = session;
    const selectedID = value;
    for (const repository of recentRepositories ?? []) resolvedRepositories.current.set(String(repository.id),repository);
    const retained = selectedID
      ? (resolvedRepositories.current.get(selectedID) ??
        (selectedRef.current && String(selectedRef.current.id) === selectedID
          ? selectedRef.current
          : undefined))
      : undefined;
    setSelected(retained);
    if (retained) {
      callbacks.current.onSelectedRepositoryChange?.(retained);
      callbacks.current.onValidityChange?.(true);
    } else if (!selectedID) {
      callbacks.current.onSelectedRepositoryChange?.(undefined);
      callbacks.current.onValidityChange?.(true);
    }
    const ids = uniqueIDs([
      ...(selectedID && !retained ? [selectedID] : []),
      ...recentIDs.slice(0, 5),
    ]).filter((id) => !resolvedRepositories.current.has(id));
    let cursor = 0;
    const results = new Map<string, Repository>();
    for (const id of uniqueIDs([selectedID, ...recentIDs.slice(0, 5)])) {
      const repository = resolvedRepositories.current.get(id);
      if (repository) results.set(id, repository);
    }
    const current = () =>
      mounted.current &&
      lookupSession.current === session &&
      lookupGeneration.current === generation &&
      !session.controller.signal.aborted;
    const lookup = async (id: string) => {
      const controller = new AbortController();
      session.controllers.add(controller);
      let timer = 0;
      let rejectCanceled!: (reason?: unknown) => void;
      const canceled = new Promise<never>((_, reject) => {
        rejectCanceled = reject;
      });
      const abort = () => {
        const reason = new DOMException(
          "Repository lookup canceled",
          "AbortError",
        );
        controller.abort(reason);
        rejectCanceled(reason);
      };
      session.controller.signal.addEventListener("abort", abort, {
        once: true,
      });
      try {
        const timeout = new Promise<never>((_, reject) => {
          timer = window.setTimeout(() => {
            controller.abort();
            reject(
              new DOMException("Repository lookup timed out", "TimeoutError"),
            );
          }, requestTimeout);
          session.timers.add(timer);
        });
        const result = await Promise.race([
          api.repository(id, controller.signal),
          timeout,
          canceled,
        ]);
        if (!current()) return;
        resolvedRepositories.current.set(id, result.repository);
        results.set(id, result.repository);
        if (id === selectedID && valueRef.current === selectedID) {
          setSelected(result.repository);
          setSelectedLookupFailed(false);
          callbacks.current.onSelectedRepositoryChange?.(result.repository);
          callbacks.current.onValidityChange?.(true);
        }
      } catch (reason) {
        if (isAuthInterruption(reason)) return;
        if (current() && id === selectedID && valueRef.current === selectedID) {
          setSelectedLookupFailed(
            !(reason instanceof APIError && reason.status === 404),
          );
          callbacks.current.onValidityChange?.(false);
        }
      } finally {
        window.clearTimeout(timer);
        session.timers.delete(timer);
        session.controllers.delete(controller);
        session.controller.signal.removeEventListener("abort", abort);
      }
    };
    const worker = async () => {
      while (cursor < ids.length && current()) await lookup(ids[cursor++]);
    };
    void Promise.all(
      Array.from({ length: Math.min(3, ids.length) }, worker),
    ).then(() => {
      if (current())
        setRecent(
          recentRepositories ?? recentIDs.slice(0, 5).map((id)=>results.get(id)).filter((item): item is Repository => Boolean(item)),
        );
    });
    return cancelLookups;
  }, [opened, enabled, value, recentIDs.join("|"), recentRepositories, cancelLookups]);

  const options = useMemo(
    () => unique(query ? snapshot.items : [...recent, ...snapshot.items]),
    [query, recent, snapshot.items],
  );
  const select = (id: string) => {
    cancelLookups();
    if (id === "__none__") {
      valueRef.current = "";
      onChange("");
      onQueryChange?.("");
      setSelected(undefined);
      setSelectedLookupFailed(false);
      callbacks.current.onSelectedRepositoryChange?.(undefined);
      callbacks.current.onValidityChange?.(true);
      setInput("");
      store.closeDropdown();
      return;
    }
    const repository = options.find((item) => String(item.id) === id);
    if (!repository) return;
    resolvedRepositories.current.set(id, repository);
    valueRef.current = id;
    setSelected(repository);
    setSelectedLookupFailed(false);
    callbacks.current.onSelectedRepositoryChange?.(repository);
    callbacks.current.onValidityChange?.(true);
    onChange(id, repository);
    onQueryChange?.("");
    setInput("");
    store.closeDropdown();
  };
  const retrySelected = () => {
    const selectedID = valueRef.current;
    if (!selectedID || !openedRef.current || !enabledRef.current) return;
    cancelLookups();
    const generation = ++lookupGeneration.current;
    const session: LookupSession = {
      generation,
      controller: new AbortController(),
      controllers: new Set(),
      timers: new Set(),
    };
    lookupSession.current = session;
    const controller = new AbortController();
    session.controllers.add(controller);
    setSelectedLookupFailed(false);
    let timer = 0;
    const current = () =>
      mounted.current &&
      lookupSession.current === session &&
      lookupGeneration.current === generation &&
      valueRef.current === selectedID;
    const timeout = new Promise<never>((_, reject) => {
      timer = window.setTimeout(() => {
        controller.abort();
        reject(new DOMException("Repository lookup timed out", "TimeoutError"));
      }, requestTimeout);
      session.timers.add(timer);
    });
    void Promise.race([api.repository(selectedID, controller.signal), timeout])
      .then((result) => {
        if (!current()) return;
        resolvedRepositories.current.set(selectedID, result.repository);
        setSelected(result.repository);
        setSelectedLookupFailed(false);
        callbacks.current.onSelectedRepositoryChange?.(result.repository);
        callbacks.current.onValidityChange?.(true);
      })
      .catch((reason) => {
        if (isAuthInterruption(reason)) return;
        if (!current()) return;
        setSelectedLookupFailed(
          !(reason instanceof APIError && reason.status === 404),
        );
        callbacks.current.onValidityChange?.(false);
      })
      .finally(() => {
        window.clearTimeout(timer);
        session.timers.delete(timer);
        session.controllers.delete(controller);
        if (lookupSession.current === session) lookupSession.current = null;
      });
  };

  if (variant === "design")
    return (
      <section className="design-section">
        <label className="design-label" htmlFor="design-repository">
          Repository
        </label>
        <div className="design-repository">
          {selected && !store.dropdownOpened ? (
            <span className="design-search-icon">
              <RepositorySourceIcon source={selected.source} labelled />
            </span>
          ) : (
            <span className="design-search-icon" aria-hidden="true">
              ⌕
            </span>
          )}
          <input
            {...technicalText}
            id="design-repository"
            aria-label="Search repositories"
            type="search"
            placeholder={
              enabled
                ? "Search repositories…"
                : "Connect GitLab or GitHub to choose a repository"
            }
            autoComplete="off"
            role="combobox"
            aria-expanded={store.dropdownOpened}
            aria-autocomplete="list"
            aria-controls="design-repository-results"
            aria-activedescendant={
              active >= 0 ? "design-repo-" + options[active]?.id : undefined
            }
            disabled={!enabled || !opened}
            value={
              store.dropdownOpened
                ? input
                : (selected?.path_with_namespace ?? input)
            }
            onFocus={() => {
              setInput(selected?.path_with_namespace ?? input);
              store.openDropdown();
              setActive(-1);
            }}
            onChange={(event) => {
              setInput(event.target.value);
              onQueryChange?.(event.target.value);
              valueRef.current = "";
              onChange("");
              setSelected(undefined);
              setActive(-1);
              store.openDropdown();
            }}
            onKeyDown={(event) => {
              if (event.key === "Escape" && store.dropdownOpened) {
                event.preventDefault();
                event.stopPropagation();
                store.closeDropdown();
              }
              if (event.key === "ArrowDown" || event.key === "ArrowUp") {
                event.preventDefault();
                store.openDropdown();
                if (options.length)
                  setActive((current) =>
                    current < 0
                      ? event.key === "ArrowUp"
                        ? options.length - 1
                        : 0
                      : (current +
                          (event.key === "ArrowDown" ? 1 : options.length - 1) +
                          options.length) %
                        options.length,
                  );
              }
              if (event.key === "Enter") {
                event.preventDefault();
                if (options[Math.max(0, active)])
                  select(String(options[Math.max(0, active)].id));
              }
            }}
          />
          <button
            type="button"
            className="design-clear"
            aria-label="Clear repository"
            hidden={!input && !value}
            onClick={() => select("__none__")}
          >
            ×
          </button>
        </div>
        <div
          id="design-repository-results"
          className="design-repo-results"
          role="listbox"
          aria-label="Repositories"
          hidden={!store.dropdownOpened}
        >
          {options.map((item, i) => (
            <button
              type="button"
              role="option"
              key={item.id}
              id={"design-repo-" + item.id}
              aria-selected={i === active}
              aria-description={repositorySourceName(item.source)}
              onMouseDown={(event) => event.preventDefault()}
              onClick={() => select(String(item.id))}
            >
              <RepositorySourceIcon source={item.source} />
              {item.path_with_namespace}
            </button>
          ))}
          {incompleteSourcesText(snapshot.incomplete).map((line) => (
            <p key={line} className="design-picker-feedback" role="status">
              {line}
            </p>
          ))}
          {loading && (
            <p className="design-picker-feedback" role="status">
              Loading repositories…
            </p>
          )}
          {!loading && snapshot.status === "success" && !options.length && (
            <p className="design-picker-feedback">
              No matching repositories. Clear the search to start with a blank
              workspace.
            </p>
          )}
          {snapshot.failedPage && (
            <p className="design-picker-feedback" role="alert">
              Repository list could not be loaded.
              <button
                type="button"
                className="design-link"
                onClick={() =>
                  search(query, snapshot.failedPage!, snapshot.failedPage! > 1)
                }
              >
                Retry
              </button>
            </p>
          )}
          {snapshot.nextPage && !snapshot.failedPage && (
            <button
              type="button"
              className="design-link"
              disabled={loading}
              onClick={() => search(query, snapshot.nextPage!, true)}
            >
              Show more
            </button>
          )}
        </div>
        <p className="design-hint" data-repository-hint>
          {value
            ? selected
              ? "A copy of this repository will be added to your workspace."
              : `Repository ${value} is unavailable`
            : "Optional. Leave empty for a blank workspace."}
        </p>
        {selectedLookupFailed && (
          <button type="button" className="design-link" onClick={retrySelected}>
            Retry lookup
          </button>
        )}
      </section>
    );
  return (
    <Stack gap="xs">
      <Text fw={700}>Repository</Text>
      <Combobox store={store} onOptionSubmit={select}>
        <Combobox.Target>
          <Input
            {...technicalText}
            autoFocus
            aria-label="Search repositories"
            placeholder={
              enabled
                ? "Search repositories…"
                : "Connect GitLab or GitHub to search repositories"
            }
            disabled={!enabled || !opened}
            value={
              store.dropdownOpened
                ? input
                : (selected?.path_with_namespace ?? "")
            }
            onFocus={() => store.openDropdown()}
            onChange={(event) => {
              setInput(event.currentTarget.value);
              store.openDropdown();
            }}
            rightSection={loading ? <Loader size="xs" /> : undefined}
          />
        </Combobox.Target>
        <Combobox.Dropdown>
          <Combobox.Options mah={300} style={{ overflowY: "auto" }}>
            <Combobox.Option value="__none__">No repository</Combobox.Option>
            {!query && recent.length > 0 && (
              <Combobox.Group label="Recent">
                {recent.map((item) => (
                  <RepositoryOption key={item.id} item={item} />
                ))}
              </Combobox.Group>
            )}
            <Combobox.Group label={query ? "Search results" : "Repositories"}>
              {options
                .filter(
                  (item) =>
                    query ||
                    !recent.some((recentItem) => recentItem.id === item.id),
                )
                .map((item) => (
                  <RepositoryOption key={item.id} item={item} />
                ))}
            </Combobox.Group>
            {!loading &&
              snapshot.status === "success" &&
              options.length === 0 &&
              !snapshot.failedPage && (
                <Combobox.Empty>No repositories found</Combobox.Empty>
              )}
            {incompleteSourcesText(snapshot.incomplete).map((line) => (
              <Text key={line} size="sm" c="dimmed" p="xs" role="status">
                {line}
              </Text>
            ))}
            {snapshot.failedPage && (
              <Text size="sm" c="var(--color-danger)" p="xs">
                Repository list could not be loaded. Search by name or retry.
              </Text>
            )}
            {snapshot.nextPage && !snapshot.failedPage && (
              <Group justify="center" p="xs">
                <Button
                  size="xs"
                  variant="subtle"
                  disabled={loading}
                  onClick={(event) => {
                    event.preventDefault();
                    search(query, snapshot.nextPage!, true);
                  }}
                >
                  Load more
                </Button>
              </Group>
            )}
            {snapshot.failedPage && (
              <Group justify="center" p="xs">
                <Button
                  size="xs"
                  variant="light"
                  disabled={loading}
                  onClick={() =>
                    search(
                      query,
                      snapshot.failedPage!,
                      snapshot.failedPage! > 1,
                    )
                  }
                >
                  Retry
                </Button>
              </Group>
            )}
          </Combobox.Options>
        </Combobox.Dropdown>
      </Combobox>
      {value ? (
        <Group gap="xs">
          <Badge variant="light">Selected</Badge>
          {selected && (
            <RepositorySourceIcon source={selected.source} labelled />
          )}
          <Text size="sm">
            {selected?.path_with_namespace ??
              `Repository ${value} is unavailable`}
          </Text>
          {selectedLookupFailed && (
            <Button variant="light" size="compact-sm" onClick={retrySelected}>
              Retry lookup
            </Button>
          )}
          <Button
            variant="subtle"
            size="compact-sm"
            onClick={() => {
              if (enabled) {
                setInput("");
                store.openDropdown();
              } else {
                valueRef.current = "";
                cancelLookups();
                onChange("");
              }
            }}
          >
            {enabled ? "Change" : "Remove"}
          </Button>
        </Group>
      ) : (
        <Text size="sm" c="dimmed">
          No repository
        </Text>
      )}
    </Stack>
  );
}

function RepositoryOption({ item }: { item: Repository }) {
  return (
    <Combobox.Option
      value={String(item.id)}
      aria-description={repositorySourceName(item.source)}
    >
      <Group gap={6} wrap="nowrap">
        <RepositorySourceIcon source={item.source} />
        {item.path_with_namespace}
      </Group>
    </Combobox.Option>
  );
}
function unique(items: Repository[]) {
  return [...new Map(items.map((item) => [item.id, item])).values()];
}
function uniqueIDs(ids: string[]) {
  return [...new Set(ids.filter(Boolean))];
}
