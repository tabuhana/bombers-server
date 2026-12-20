// bombers-react:react
var __g = globalThis["__BOMBERS_REACT__"];
var Activity = __g["Activity"];
var Children = __g["Children"];
var Component = __g["Component"];
var Fragment = __g["Fragment"];
var Profiler = __g["Profiler"];
var PureComponent = __g["PureComponent"];
var StrictMode = __g["StrictMode"];
var Suspense = __g["Suspense"];
var __CLIENT_INTERNALS_DO_NOT_USE_OR_WARN_USERS_THEY_CANNOT_UPGRADE = __g["__CLIENT_INTERNALS_DO_NOT_USE_OR_WARN_USERS_THEY_CANNOT_UPGRADE"];
var __COMPILER_RUNTIME = __g["__COMPILER_RUNTIME"];
var act = __g["act"];
var cache = __g["cache"];
var cacheSignal = __g["cacheSignal"];
var captureOwnerStack = __g["captureOwnerStack"];
var cloneElement = __g["cloneElement"];
var createContext = __g["createContext"];
var createElement = __g["createElement"];
var createRef = __g["createRef"];
var forwardRef = __g["forwardRef"];
var isValidElement = __g["isValidElement"];
var lazy = __g["lazy"];
var memo = __g["memo"];
var startTransition = __g["startTransition"];
var unstable_useCacheRefresh = __g["unstable_useCacheRefresh"];
var use = __g["use"];
var useActionState = __g["useActionState"];
var useCallback = __g["useCallback"];
var useContext = __g["useContext"];
var useDebugValue = __g["useDebugValue"];
var useDeferredValue = __g["useDeferredValue"];
var useEffect = __g["useEffect"];
var useEffectEvent = __g["useEffectEvent"];
var useId = __g["useId"];
var useImperativeHandle = __g["useImperativeHandle"];
var useInsertionEffect = __g["useInsertionEffect"];
var useLayoutEffect = __g["useLayoutEffect"];
var useMemo = __g["useMemo"];
var useOptimistic = __g["useOptimistic"];
var useReducer = __g["useReducer"];
var useRef = __g["useRef"];
var useState = __g["useState"];
var useSyncExternalStore = __g["useSyncExternalStore"];
var useTransition = __g["useTransition"];
var version = __g["version"];

// project:src/util.ts
function clamp(v, lo, hi) {
  return Math.min(hi, Math.max(lo, v));
}

// project:src/main.ts
var VERSION = "1.0.0";
function createWorld(seed) {
  let t = 0;
  return { seed, tick: (dt) => t = clamp(t + dt, 0, 10) };
}
function useTicks() {
  const [n] = useState(0);
  return n;
}
var main_default = createWorld;
export {
  VERSION,
  createWorld,
  main_default as default,
  useTicks
};
