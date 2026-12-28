import React, { createContext, useContext, useEffect, useState, useCallback, useRef } from 'react';
import { Printer, Job, Agent, Candidate } from '../types';
import { api, jobPageLoader, type JobPage, getStoredToken, setStoredToken, TOKEN_KEY, THEME_KEY } from '../api';

interface AppContextType {
  token: string;
  setToken: (t: string) => void;
  isAuthenticated: boolean;
  logout: () => void;

  theme: 'dark' | 'light';
  toggleTheme: () => void;

  autoRefresh: boolean;
  setAutoRefresh: (val: boolean) => void;
  sseConnected: boolean;

  printers: Printer[];
  jobs: Job[];
  jobPage?: JobPage;
  jobsError: string;
  agents: Agent[];
  candidates: Candidate[];
  fleetStats: {
    total: number;
    usable: number;
    notUsable: number;
    queuedTotal: number;
  };

  loading: boolean;
  lastUpdated: Date | null;
  refreshAll: () => Promise<void>;
  refreshPrinters: () => Promise<void>;
  refreshJobs: () => Promise<void>;
  refreshAgents: () => Promise<void>;
  refreshCandidates: () => Promise<void>;
}

const AppContext = createContext<AppContextType | null>(null);

export const AppProvider: React.FC<{ children: React.ReactNode }> = ({ children }) => {
  const [token, setTokenState] = useState<string>(getStoredToken());
  const [theme, setTheme] = useState<'dark' | 'light'>('dark');
  const [autoRefresh, setAutoRefreshState] = useState<boolean>(() => {
    const saved = localStorage.getItem('cps.autoRefresh');
    return saved === null ? true : saved === 'true';
  });
  const setAutoRefresh = useCallback((val: boolean) => {
    setAutoRefreshState(val);
    localStorage.setItem('cps.autoRefresh', String(val));
  }, []);
  const [sseConnected, setSseConnected] = useState<boolean>(false);

  const [printers, setPrinters] = useState<Printer[]>([]);
  const [jobPage, setJobPage] = useState<JobPage>();
  const [jobsError, setJobsError] = useState('');
  const jobsRequest = useRef<ReturnType<typeof jobPageLoader> | null>(null);
  const [agents, setAgents] = useState<Agent[]>([]);
  const [candidates, setCandidates] = useState<Candidate[]>([]);
  const [loading, setLoading] = useState<boolean>(false);
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null);

  const sseAbortRef = useRef<AbortController | null>(null);

  // Init theme
  useEffect(() => {
    const savedTheme = (localStorage.getItem(THEME_KEY) as 'dark' | 'light') || 'dark';
    setTheme(savedTheme);
    document.documentElement.dataset.theme = savedTheme;
  }, []);

  const toggleTheme = () => {
    const next = theme === 'dark' ? 'light' : 'dark';
    setTheme(next);
    localStorage.setItem(THEME_KEY, next);
    document.documentElement.dataset.theme = next;
  };

  const setToken = (t: string) => {
    jobsRequest.current?.abort();
    jobsRequest.current = null;
    setJobPage(undefined);
    setJobsError('');
    setTokenState(t);
    setStoredToken(t);
  };

  const logout = () => {
    setToken('');
    setPrinters([]);
    setAgents([]);
    setCandidates([]);
    if (sseAbortRef.current) {
      sseAbortRef.current.abort();
      sseAbortRef.current = null;
    }
    setSseConnected(false);
  };

  const refreshPrinters = useCallback(async () => {
    if (!token) return;
    try {
      const res = await api.getFleet();
      // The server lists printers in map order, which changes on every call: sort so tiles
      // and rows keep their place across refreshes.
      setPrinters(
        (res.items || []).sort(
          (a, b) =>
            (a.name || a.printer_id).localeCompare(b.name || b.printer_id) ||
            a.printer_id.localeCompare(b.printer_id),
        ),
      );
      setLastUpdated(new Date());
    } catch (e: any) {
      if (e.status === 401) logout();
    }
  }, [token]);

  const refreshJobs = useCallback(async () => {
    if (!token) return;
    jobsRequest.current ??= jobPageLoader({}, setJobPage, setJobsError);
    await jobsRequest.current.refresh();
  }, [token]);

  const refreshAgents = useCallback(async () => {
    if (!token) return;
    try {
      const res = await api.getAgents();
      setAgents(res.items || []);
    } catch {
      // ignore
    }
  }, [token]);

  const refreshCandidates = useCallback(async () => {
    if (!token) return;
    try {
      const res = await api.getCandidates(false);
      setCandidates(res.items || []);
    } catch {
      // ignore
    }
  }, [token]);

  const refreshAll = useCallback(async () => {
    if (!token) return;
    setLoading(true);
    await Promise.allSettled([
      refreshPrinters(),
      refreshJobs(),
      refreshAgents(),
      refreshCandidates(),
    ]);
    setLoading(false);
  }, [token, refreshPrinters, refreshJobs, refreshAgents, refreshCandidates]);

  // Initial load on token
  useEffect(() => {
    if (token) {
      refreshAll();
    }
  }, [token]);

  // Polling: 5s fallback while SSE is disconnected; light 30s background sync while Live
  // to cover items SSE does not push (agent heartbeats, discovery candidates, metadata edits).
  useEffect(() => {
    if (!token || !autoRefresh) return;
    if (!sseConnected) {
      const interval = setInterval(() => {
        refreshPrinters();
        refreshJobs();
        refreshAgents();
      }, 5000);
      return () => clearInterval(interval);
    }
    const interval = setInterval(() => {
      refreshPrinters();
      refreshAgents();
      refreshCandidates();
    }, 30000);
    return () => clearInterval(interval);
  }, [token, autoRefresh, sseConnected, refreshPrinters, refreshJobs, refreshAgents, refreshCandidates]);

  // SSE Stream: active only while authenticated and autoRefresh is enabled
  useEffect(() => {
    if (!token || !autoRefresh) {
      if (sseAbortRef.current) {
        sseAbortRef.current.abort();
        sseAbortRef.current = null;
      }
      setSseConnected(false);
      return;
    }

    let active = true;
    let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
    let watchdogTimer: ReturnType<typeof setTimeout> | null = null;
    let pendingPrinters = false;
    let pendingJobs = false;
    let flushTimer: ReturnType<typeof setTimeout> | null = null;

    const scheduleFlush = (printersFlag: boolean, jobsFlag: boolean) => {
      pendingPrinters = pendingPrinters || printersFlag;
      pendingJobs = pendingJobs || jobsFlag;
      if (flushTimer) return;
      flushTimer = setTimeout(() => {
        flushTimer = null;
        if (!active) return;
        const doPrinters = pendingPrinters;
        const doJobs = pendingJobs;
        pendingPrinters = false;
        pendingJobs = false;
        if (doPrinters) refreshPrinters();
        if (doJobs) refreshJobs();
      }, 150);
    };

    const clearWatchdog = () => {
      if (watchdogTimer) {
        clearTimeout(watchdogTimer);
        watchdogTimer = null;
      }
    };

    const armWatchdog = (controller: AbortController) => {
      clearWatchdog();
      // Server sends ": keepalive" every 15s; if silent for 35s, assume proxy/network dropped it.
      watchdogTimer = setTimeout(() => {
        watchdogTimer = null;
        controller.abort();
      }, 35000);
    };

    const scheduleReconnect = () => {
      if (!active) return;
      if (reconnectTimer) clearTimeout(reconnectTimer);
      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        if (active) connectSSE();
      }, 5000);
    };

    const connectSSE = async () => {
      if (sseAbortRef.current) {
        sseAbortRef.current.abort();
      }
      const controller = new AbortController();
      sseAbortRef.current = controller;

      try {
        const res = await fetch('/api/v1/events?topics=printer.status,job.state,job.spooler', {
          headers: {
            Authorization: `Bearer ${token}`,
            Accept: 'text/event-stream',
          },
          signal: controller.signal,
        });

        if (res.status === 401) {
          if (active) logout();
          return;
        }

        if (!res.ok || !res.body) {
          if (active) {
            setSseConnected(false);
            scheduleReconnect();
          }
          return;
        }

        if (active) {
          setSseConnected(true);
          // Catch up any events missed while disconnected.
          scheduleFlush(true, true);
        }
        armWatchdog(controller);

        const reader = res.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';

        while (active) {
          const { value, done } = await reader.read();
          if (done) break;
          armWatchdog(controller);
          buffer += decoder.decode(value, { stream: true }).replace(/\r\n/g, '\n');

          let splitIdx: number;
          while ((splitIdx = buffer.indexOf('\n\n')) >= 0) {
            const frame = buffer.slice(0, splitIdx);
            buffer = buffer.slice(splitIdx + 2);

            const evMatch = /^event:\s*(.+)$/m.exec(frame);
            const evType = evMatch ? evMatch[1].trim() : '';

            if (evType === 'printer.status') {
              scheduleFlush(true, false);
            } else if (evType === 'job.spooler') {
              scheduleFlush(false, true);
            } else if (evType === 'job.state') {
              scheduleFlush(true, true);
            }
          }
        }

        clearWatchdog();
        if (active) {
          setSseConnected(false);
          scheduleReconnect();
        }
      } catch (err: any) {
        clearWatchdog();
        if (active) {
          setSseConnected(false);
          // Reconnect on both network errors and watchdog aborts while effect is still active.
          if (sseAbortRef.current === controller) {
            scheduleReconnect();
          }
        }
      }
    };

    connectSSE();

    return () => {
      active = false;
      clearWatchdog();
      if (flushTimer) {
        clearTimeout(flushTimer);
        flushTimer = null;
      }
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      if (sseAbortRef.current) {
        sseAbortRef.current.abort();
        sseAbortRef.current = null;
      }
      setSseConnected(false);
    };
  }, [token, autoRefresh, refreshPrinters, refreshJobs]);

  const queuedTotal = printers.reduce((acc, p) => acc + (p.queue_depth || 0), 0);
  const usable = printers.filter((p) => p.usable).length;
  const notUsable = printers.length - usable;

  return (
    <AppContext.Provider
      value={{
        token,
        setToken,
        isAuthenticated: !!token,
        logout,
        theme,
        toggleTheme,
        autoRefresh,
        setAutoRefresh,
        sseConnected,
        printers,
        jobs: jobPage?.items || [],
        jobPage,
        jobsError,
        agents,
        candidates,
        fleetStats: {
          total: printers.length,
          usable,
          notUsable,
          queuedTotal,
        },
        loading,
        lastUpdated,
        refreshAll,
        refreshPrinters,
        refreshJobs,
        refreshAgents,
        refreshCandidates,
      }}
    >
      {children}
    </AppContext.Provider>
  );
};

export const useApp = () => {
  const ctx = useContext(AppContext);
  if (!ctx) throw new Error('useApp must be used within AppProvider');
  return ctx;
};
