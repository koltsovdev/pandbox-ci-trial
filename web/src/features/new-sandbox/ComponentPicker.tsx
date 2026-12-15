import { useProtectedRead } from '../auth/useProtectedRead';
import { isAuthInterruption } from '../auth/authOutcome';
import { useEffect, useRef, useState } from "react";
import {
  api,
  APIError,
  type Component,
  type ComponentKind,
 type ComponentVersions,
 type CatalogRequest,
  type EnvironmentSelector,
} from "../../api";
import {observeComponentCatalog,catalogNotice} from "./componentCatalog";
import { components, metadata, unavailableText, type Choice } from "./components";
import type { EnvironmentDefinition } from "../../api";
import { Button } from "../../ui/Button";
import { Input } from "../../ui/Input";
import { ListboxOption } from "../../ui/ListboxOption";

type Version = {
  version: string;
  name: string;
  description: string;
  symbol: string;
  current?: string;
};
export type Picker =
  | { type: "components" }
  | { type: "versions"; kind: ComponentKind; choice: Choice; name?: string };
export function ComponentPicker({
  picker,
  definition,
  onClose,
  onComponent,
  onVersion,
  onLatest,
}: {
  picker: Picker;
  definition: EnvironmentDefinition;
  onClose: () => void;
  onComponent: (component: Component) => void;
  onVersion: (selector: EnvironmentSelector) => void;
  onLatest: (key: string, version: string) => void;
}) {
  const [query, setQuery] = useState("");
 const [catalogState,setCatalogState]=useState<ComponentVersions|null>(null);
 const [clock,setClock]=useState(performance.now());
 const observedClock=useRef(performance.now());
 const pendingCommand=useRef<CatalogRequest|undefined>(undefined);
 const catalogRevision=useRef<number|undefined>(undefined);
 const catalogSnapshot=useRef<string|undefined>(undefined);
 useEffect(()=>{const timer=window.setInterval(()=>setClock(performance.now()),1000);return()=>window.clearInterval(timer)},[]);
  const [listing, setListing] = useState<{
    items: (Component | Version)[];
    next: number | null;
    limit: number;
    total?: number;
    snapshot?: string;
  }>({items: [], next: null, limit: 20});
  const {items, next, limit, total} = listing;
  const pageEpoch = useRef(0);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState(false);
  const [retry, setRetry] = useState(0);

  const [active, setActive] = useState(-1);
  const input = useRef<HTMLInputElement>(null);
  const generation = useRef(0);
  const latestCallback = useRef(onLatest);
  latestCallback.current = onLatest;
  const isVersions = picker.type === "versions";
  const kind = isVersions ? picker.kind : "tools";
  const componentID = isVersions ? picker.choice.id : "";
  const toolName = isVersions ? picker.name ?? metadata(componentID, kind).name : null;
  const listID =
    "design-picker-" +
    (isVersions ? "versions-" + componentID : "components-components");
  useEffect(
    () => () => {
      generation.current++;
    },
    [],
  );
  useEffect(() => {
    input.current?.focus({ preventScroll: true });
    input.current?.scrollIntoView?.({ block: "nearest" });
  }, []);
  useProtectedRead(() => {
    const controller = new AbortController();
    const sequence = ++generation.current;
    setLoading(true);
    setError(false);
    setActive(-1);
    pageEpoch.current++;
    catalogRevision.current = undefined;
    catalogSnapshot.current = undefined;
    setListing({items: [], next: null, limit: 20});
    const valid = () =>
      !controller.signal.aborted && sequence === generation.current;
    const load = async () => {
      try {
        if (!isVersions) {
          const result = await api.components(
            query,
            1,
            controller.signal,
            components(definition).map((item) => item.key),
          );
          if (valid()) {
            setListing({items: result.components, next: result.next_page, total: result.total_count, limit: 20});
          }
        } else {
          const command=pendingCommand.current;pendingCommand.current=undefined;
          await observeComponentCatalog(kind,componentID,query,controller.signal,(result)=>{
           if (!valid()) return;
           observedClock.current=performance.now();setCatalogState(result);
           const snapshot = `${sequence}:${result.catalog_revision}:${result.fresh ? result.latest_version : ""}`;
           if (catalogSnapshot.current !== snapshot) pageEpoch.current++;
           catalogSnapshot.current=snapshot;
           catalogRevision.current=result.catalog_revision;
           if(result.fresh&&result.latest_version) latestCallback.current(kind+":"+componentID,result.latest_version);
           const versions=result.versions.map(versionOption);
           if(!query.trim()&&result.fresh&&result.latest_version) versions.unshift({version:"latest",name:"Latest",description:"Resolve the latest stable version when preparing",symbol:"↗",current:result.latest_version});
           setListing(current => current.snapshot === snapshot ? current : {
             items: versions, next: result.next_page, limit: 20, snapshot,
             total: result.total_count===undefined?undefined:result.total_count+(!query.trim()&&result.fresh&&result.latest_version?1:0),
           });
           setLoading(false);setError(false);
          },command);
        }
      } catch (reason) {
        if (isAuthInterruption(reason)) return;
        if (valid()) setError(true);
      } finally {
        if (valid()) setLoading(false);
      }
    };
    const timer = window.setTimeout(() => void load(), 150);
    return () => {
      window.clearTimeout(timer);
      controller.abort();
    };
  }, [query, retry, isVersions, kind, componentID]);
  const added = components(definition).map((item) => item.key);
  const filtered = items.filter(
    (item) =>
      "version" in item || !added.includes(item.kind + ":" + item.short),
  );
  const visible = filtered.slice(0, limit);
  const available = loading || error ? [] : visible;
  const remaining =
    total === undefined ? undefined : Math.max(0, total - visible.length);
  const choose = (item: Component | Version) => {
    if (loading || error) return;
    if ("version" in item)
      onVersion(
        item.version === "latest"
          ? { kind: "latest" }
          : { kind: "exact", version: item.version },
      );
    else if (!item.unavailable_reason) onComponent(item);
  };
  const more = async () => {
    if (loading) return;
    if (!next) {
      setListing(current => ({...current, limit: current.limit + 20}));
      return;
    }
    const seq = generation.current;
    const epoch = pageEpoch.current;
    const snapshot = listing.snapshot;
    const revision = catalogRevision.current;
    const validPage = () => seq === generation.current && epoch === pageEpoch.current;
    setLoading(true);
    try {
      if (isVersions) {
        const result = await api.componentVersions(
          kind,
          componentID,
          query,
          next,
          undefined,
          revision,
        );
        if (validPage() && result.catalog_revision === revision) {
          // Polling may already have queued a replacement snapshot in React.
          setListing(current => current.snapshot !== snapshot ? current : {
            ...current, items: [...current.items, ...result.versions.map(versionOption)],
            next: result.next_page, limit: current.limit + 20,
          });
        }
      } else {
        const result = await api.components(query, next, undefined, added);
        if (validPage()) {
          setListing(current => ({...current, items: [...current.items, ...result.components],
            next: result.next_page, limit: current.limit + 20}));
        }
      }
    } catch (reason) {
      if (isAuthInterruption(reason)) return;
      if (validPage()) {
       if(reason instanceof APIError&&reason.code==="catalog_revision_changed") {setRetry(value=>value+1)} else setError(true);
      }
    } finally {
      if (validPage()) setLoading(false);
    }
  };
const notice=catalogState?catalogNotice(catalogState,query):"";
 const serverTime=catalogState?Date.parse(catalogState.server_time)+clock-observedClock.current:0;
 const cooldown=catalogState?.refresh.next_attempt_at?Date.parse(catalogState.refresh.next_attempt_at)-serverTime:0;
 const retryDiscovery=isVersions&&catalogState?.refresh.phase==="failed";
 const feedback = loading
    ? isVersions
      ? "Loading versions…"
      : "Searching catalog…"
    : error
      ? isVersions
        ? "Versions could not be loaded. Your selection is unchanged."
        : "The component catalog could not be loaded."
      : notice ? notice : visible.length
        ? ""
        : isVersions
          ? "No matching versions. Try a branch such as 1.6, or clear the search to browse."
          : "No matching components. Try another name or alias.";
  return (
    <div className="design-picker">
      <div className="design-picker-header">
        <strong>{toolName ? toolName + " version" : "Add a component"}</strong>
        <Button
          appearance="icon"
          variant="secondary"
          aria-label="Close component picker"
          onClick={onClose}
        >
          ×
        </Button>
      </div>
      <Input
        ref={input}
        type="search"
        className="design-picker-search"
        role="combobox"
        aria-expanded="true"
        aria-autocomplete="list"
        autoComplete="off"
        spellCheck={false}
        autoCorrect="off"
        autoCapitalize="none"
        aria-label={
          toolName ? "Search versions for " + toolName : "Search components"
        }
        placeholder={
          toolName ? "Search versions" : "Name or alias, e.g. go, postgres, chromium"
        }
        value={query}
        aria-controls={listID}
        aria-activedescendant={available[active] ? listID + "-" + active : undefined}
        onChange={(event) => setQuery(event.target.value)}
        onKeyDown={(event) => {
          if (event.key === "Escape") {
            event.preventDefault();
            event.stopPropagation();
            onClose();
          } else if (event.key === "ArrowDown" || event.key === "ArrowUp") {
            event.preventDefault();
            const enabled = available
              .map((item, i) =>
                !("unavailable_reason" in item && item.unavailable_reason)
                  ? i
                  : -1,
              )
              .filter((i) => i >= 0);
            if (enabled.length) {
              const index = enabled.indexOf(active);
              const next =
                index < 0
                  ? event.key === "ArrowUp"
                    ? enabled.length - 1
                    : 0
                  : (index +
                      (event.key === "ArrowDown" ? 1 : enabled.length - 1)) %
                    enabled.length;
              setActive(enabled[next]);
              input.current?.parentElement
                ?.querySelector("#" + listID + "-" + enabled[next])
                ?.scrollIntoView({ block: "nearest" });
            }
          } else if (event.key === "Enter") {
            event.preventDefault();
            const item =
              active >= 0
                ? available[active]
                : available.find(
                    (item) =>
                      !(
                        "unavailable_reason" in item && item.unavailable_reason
                      ),
                  );
            if (item) choose(item);
          }
        }}
      />
      <p className="design-picker-caption">
        {isVersions
          ? "Choose from the list. Searching keeps your current selection."
          : query
            ? "Best matches first"
            : "Suggested components. Search the full catalog by name or alias."}
      </p>
      <div
        id={listID}
        className="design-picker-results"
        role="listbox"
        aria-label={toolName ? toolName + " versions" : "Available components"}
        aria-busy={loading}
      >
        {!loading &&
          !error &&
          visible.map((item, i) => {
            const version = "version" in item;
            const unavailable =
              !version && item.unavailable_reason ? unavailableText(item, added) : "";
            const label = version
              ? item.name
              : item.name + " — " + (unavailable || item.description);
            const current =
              version &&
              isVersions &&
              (item.version === "latest"
                ? picker.choice.selector.kind === "latest"
                : picker.choice.selector.kind === "exact" &&
                  picker.choice.selector.version === item.version);
            return (
              <ListboxOption
                key={version ? item.version : item.kind + ":" + item.short}
                id={listID + "-" + i}
                aria-selected={version ? current : i === active}
                active={version && i === active}
                tabIndex={version ? -1 : undefined}
                aria-label={label}
                disabled={Boolean(unavailable)}
                onClick={() => choose(item)}
                symbol={version ? "#" : item.symbol}
                title={item.name}
                description={version && item.version === "latest"
                  ? item.current || "Use the latest available version"
                  : unavailable || item.description}
                meta={version ? undefined : ""}
              />
            );
          })}
      </div>
      <p
        className="design-picker-feedback"
        role="status"
        aria-live="polite"
        hidden={!feedback}
      >
        {feedback}
        {(error||retryDiscovery) && (
          <>
            <br />
            <Button
              variant="link"
              disabled={loading||(retryDiscovery&&cooldown>0)}
              onClick={() => {if(retryDiscovery&&catalogState) pendingCommand.current={action:"retry",expected_generation:catalogState.refresh.generation};setRetry(value=>value+1)}}
            >
              Retry
            </Button>
          </>
        )}
      </p>
      <Button
        variant="link"
        className="design-more"
        hidden={(!next && filtered.length <= limit) || loading || error}
        onClick={() => void more()}
      >
        {remaining === undefined ? "Show more" : `Show more (${remaining})`}
      </Button>
    </div>
  );
}
function versionOption(item: { version: string }): Version {
  return {
    version: item.version,
    name: item.version,
    description: /[a-z]/i.test(item.version) ? "Prerelease" : "Fixed version",
    symbol: "#",
  };
}
