import React, { useEffect, useRef, useState } from 'react';
import { useApp } from '../context/AppContext';
import { useI18n } from '../i18n/context';
import { Job, JobAttempt } from '../types';
import { api, jobPageLoader, type JobPage } from '../api';
import { useToast } from '../components/Toast';
import { CopyButton } from '../components/CopyButton';
import { ModalBackdrop } from '../components/ModalBackdrop';
import { RelativeTime } from '../components/RelativeTime';
import {
  Search,
  Ban,
  RotateCw,
  X,
  History,
  AlertTriangle,
  CheckCircle2,
  XCircle,
} from 'lucide-react';

export const JobsView: React.FC = () => {
  const { jobPage, jobsError, printers, refreshJobs } = useApp();
  const { t, tJobState } = useI18n();
  const { toast } = useToast();

  const [client, setClient] = useState('');
  const [before, setBefore] = useState<string[]>([]);
  const [stateFilter, setStateFilter] = useState<string>('');
  const [printerFilter, setPrinterFilter] = useState<string>('');
  const [search, setSearch] = useState<string>('');
  const [selectedJob, setSelectedJob] = useState<Job | null>(null);
  const [attempts, setAttempts] = useState<JobAttempt[]>([]);
  const [loadingAttempts, setLoadingAttempts] = useState(false);
  const activeAttemptsJobRef = useRef<string | null>(null);
  const [cancellingId, setCancellingId] = useState<string | null>(null);
  const [resolvingId, setResolvingId] = useState<string | null>(null);

  const handleResolve = async (jobId: string, resolution: 'printed' | 'failed') => {
    if (resolution === 'failed' && selectedJob?.windows_spooler && !confirm(t('spooler_confirm_failed'))) return;
    setResolvingId(jobId);
    try {
      const updated = await api.resolveJob(jobId, resolution, 'Resolved via operator panel');
      toast(t('job_resolved_success'), 'success');
      if (activeAttemptsJobRef.current === jobId) setSelectedJob(updated);
      refreshJobs();
    } catch (e: any) {
      toast(e.message || 'Failed to resolve job', 'error');
    } finally {
      setResolvingId(null);
    }
  };

  // Share the latest page with Overview. Fetch filtered or older pages
  // from the server, including after live job updates and manual refreshes.
  const cursor = before[before.length - 1] || '';
  const query = search.trim();
  const customPage = !!(query || client || printerFilter || stateFilter || cursor);
  const [result, setResult] = useState<JobPage>();
  const [error, setError] = useState('');
  const changeFilter = (setter: (v: string) => void, value: string) => {
    setter(value);
    setBefore([]);
  };
  const reloadFiltered = useRef<() => void>(() => {});
  useEffect(() => {
    setResult(undefined);
    setError('');
    if (!customPage) return;
    const loader = jobPageLoader({
      client_id: client, state: stateFilter, printer_id: printerFilter, q: query, before: cursor,
    }, setResult, setError);
    const timer = window.setTimeout(() => {
      reloadFiltered.current = loader.refresh;
      void loader.refresh();
    }, query ? 200 : 0);
    return () => {
      reloadFiltered.current = () => {};
      window.clearTimeout(timer);
      loader.abort();
    };
  }, [customPage, client, stateFilter, printerFilter, query, cursor]);
  useEffect(() => { reloadFiltered.current(); }, [jobPage]);

  const page = customPage ? result : jobPage;
  // Follow live observations in an open dialog, even when the job list is filtered.
  useEffect(() => {
    setSelectedJob(previous => {
      if (!previous || ['printed', 'failed', 'cancelled'].includes(previous.state)) return previous;
      return page?.items.find(item => item.job_id === previous.job_id) ?? previous;
    });
  }, [page]);
  const filteredJobs = page?.items || [];
  const next = page?.next_before;
  const clients = jobPage?.client_ids;

  const handleCancel = async (jobId: string) => {
    setCancellingId(jobId);
    try {
      const result = await api.cancelJob(jobId);
      await refreshJobs();
      toast(result.state === 'cancel_pending' ? t('state_cancel_pending') : t('job_cancelled', { id: jobId }), 'success');
    } catch (e: any) {
      toast(e.message || 'Failed to cancel job', 'error');
    } finally {
      setCancellingId(null);
    }
  };

  const handleViewAttempts = async (j: Job) => {
    activeAttemptsJobRef.current = j.job_id;
    setSelectedJob(j);
    setAttempts([]);
    setLoadingAttempts(true);
    try {
      const res = await api.getJobAttempts(j.job_id);
      if (activeAttemptsJobRef.current !== j.job_id) return;
      setAttempts(res.items || []);
    } catch (e: any) {
      if (activeAttemptsJobRef.current !== j.job_id) return;
      toast(e.message || 'Failed to load attempts history', 'error');
    } finally {
      if (activeAttemptsJobRef.current === j.job_id) {
        setLoadingAttempts(false);
      }
    }
  };

  return (
    <div className="view-container">
      <div className="view-header">
        <div>
          <h1 className="view-title">{t('jobs_title')}</h1>
          <p className="view-subtitle">{t('jobs_subtitle')}</p>
        </div>

        <div className="header-actions">
          <button className="btn btn-secondary" onClick={() => refreshJobs()}>
            <RotateCw size={14} />
            <span>{t('refresh')}</span>
          </button>
        </div>
      </div>

      {/* Filter Bar */}
      <div className="filter-bar">
        <div className="search-input-wrap">
          <Search size={15} className="search-icon" />
          <input
            type="text"
            placeholder={t('search_jobs')}
            value={search}
            onChange={(e) => changeFilter(setSearch, e.target.value)}
          />
          {search && (
            <button className="clear-btn" onClick={() => changeFilter(setSearch, '')}>
              ×
            </button>
          )}
        </div>

        {clients && (
          <select aria-label={t('th_client')} value={client} onChange={e => changeFilter(setClient, e.target.value)}>
            <option value="">{t('all_job_clients')}</option>
            {clients.map(id => <option key={id} value={id}>{id}</option>)}
          </select>
        )}
        <select value={stateFilter} onChange={(e) => changeFilter(setStateFilter, e.target.value)}>
          <option value="">{t('all_states')}</option>
          <option value="queued">{t('state_queued')}</option>
          <option value="sending">{t('state_sending')}</option>
          <option value="agent_queued">{t('state_agent_queued')}</option>
          <option value="cancel_pending">{t('state_cancel_pending')}</option>
          <option value="dispatching">{t('state_dispatching')}</option>
          <option value="spooled">{t('state_spooled')}</option>
          <option value="printed">{t('state_printed')}</option>
          <option value="sent_unknown">{t('state_sent_unknown')}</option>
          <option value="failed">{t('state_failed')}</option>
          <option value="cancelled">{t('state_cancelled')}</option>
        </select>

        <select value={printerFilter} onChange={(e) => changeFilter(setPrinterFilter, e.target.value)}>
          <option value="">{t('all_printers')}</option>
          {printers.map((p) => (
            <option key={p.printer_id} value={p.printer_id}>
              {p.name || p.printer_id}
            </option>
          ))}
        </select>
      </div>

      {(jobsError || error) && <p role="alert" className="text-bad">{jobsError || error}</p>}
      {/* Jobs Table */}
      <div className="table-responsive">
        <table className="data-table">
          <thead>
            <tr>
              <th>{t('th_job_id')}</th>
              <th>{t('th_printer_id')}</th>
              <th>{t('status')}</th>
              <th>{t('th_client')}</th>
              <th>{t('th_doc_ref')}</th>
              <th>{t('th_payload')}</th>
              <th>{t('th_submitted')}</th>
              <th>{t('th_duration')}</th>
              <th>{t('actions')}</th>
            </tr>
          </thead>
          <tbody>
            {filteredJobs.length > 0 ? (
              filteredJobs.map((j) => {
                const canCancel = j.client_id === page?.viewer_client_id && (j.state === 'queued' || j.state === 'agent_queued' || (j.state === 'sending' && !j.windows_spooler));
                return (
                  <tr key={j.job_id}>
                    <td className="font-mono font-medium">
                      <span className="inline-flex items-center gap-1">
                        <span>{j.job_id}</span>
                        <CopyButton text={j.job_id} />
                      </span>
                    </td>
                    <td className="font-mono text-sm">{j.printer_id}</td>
                    <td>
                      <span className={`state-badge state-${j.state}`}>{tJobState(j.state)}</span>
                      {j.state === 'spooled' && j.spooler_status && (
                        <div className="text-xs text-muted mt-1">
                          {t(`spooler_${j.spooler_status}`)} · <RelativeTime iso={j.spooler_updated_at} />
                        </div>
                      )}
                      {j.attempts > 1 && (
                        <span className="badge-pill ml-1">{j.attempts} tries</span>
                      )}
                      {j.partial_write && (
                        <span className="badge-pill badge-danger ml-1">partial</span>
                      )}
                    </td>
                    <td className="text-muted text-sm">{j.client_id}</td>
                    <td className="font-mono text-sm">{j.biz_ref || j.external_id || '—'}</td>
                    <td className="text-muted text-sm">{j.payload_bytes} B</td>
                    <td className="text-muted text-sm"><RelativeTime iso={j.queued_at} /></td>
                    <td className="text-muted text-sm font-mono">{formatDuration(j)}</td>
                    <td>
                      <div className="table-btn-group">
                        <button
                          className="btn btn-xs btn-secondary"
                          onClick={() => handleViewAttempts(j)}
                          title={t('btn_attempts')}
                        >
                          <History size={11} /> {t('btn_attempts')}
                        </button>
                        {canCancel && (
                          <button
                            className="btn btn-xs btn-danger"
                            onClick={() => handleCancel(j.job_id)}
                            disabled={cancellingId === j.job_id}
                            title={t('btn_cancel')}
                          >
                            <Ban size={11} /> {t('btn_cancel')}
                          </button>
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })
            ) : (
              <tr>
                <td colSpan={9} className="text-center text-muted py-6">
                  {page ? t('no_matching_jobs') : (jobsError || error ? '—' : t('loading'))}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>

      {(before.length > 0 || next) && (
        <nav className="flex items-center justify-end gap-2" aria-label={t('jobs_title')}>
          <button className="btn btn-secondary btn-sm" disabled={!before.length}
            onClick={() => setBefore(stack => stack.slice(0, -1))}>{t('jobs_previous')}</button>
          <span className="text-sm text-muted">{t('jobs_page', { page: before.length + 1 })}</span>
          <button className="btn btn-secondary btn-sm" disabled={!next}
            onClick={() => next && setBefore(stack => [...stack, next])}>{t('jobs_next')}</button>
        </nav>
      )}

      {/* Attempts Modal */}
      {selectedJob && (
        <JobAttemptsModal
          job={selectedJob}
          attempts={attempts}
          loading={loadingAttempts}
          onClose={() => {
            activeAttemptsJobRef.current = null;
            setSelectedJob(null);
          }}
          onResolve={handleResolve}
          resolving={resolvingId === selectedJob?.job_id}
        />
      )}
    </div>
  );
};

interface JobAttemptsModalProps {
  job: Job;
  attempts: JobAttempt[];
  loading: boolean;
  onClose: () => void;
  onResolve: (jobId: string, resolution: 'printed' | 'failed') => Promise<void>;
  resolving: boolean;
}

const JobAttemptsModal: React.FC<JobAttemptsModalProps> = ({
  job: j,
  attempts,
  loading,
  onClose,
  onResolve,
  resolving,
}) => {
  const { t, tJobState } = useI18n();

  return (
    <ModalBackdrop onClose={onClose}>
      <div className="modal-card modal-lg" onClick={(e) => e.stopPropagation()}>
        <div className="modal-header">
          <div className="modal-title-wrap">
            <History size={18} className="text-accent" />
            <h2>{t('attempts_title', { id: j.job_id })}</h2>
          </div>
          <button className="modal-close-btn" onClick={onClose}>
            <X size={16} />
          </button>
        </div>

        <div className="modal-body">
          <div className="detail-grid mb-4">
            <div className="detail-item">
              <span className="detail-label">{t('th_printer_id')}</span>
              <span className="detail-val font-mono">{j.printer_id}</span>
            </div>
            <div className="detail-item">
              <span className="detail-label">{t('status')}</span>
              <span className="detail-val">
                <span className={`state-badge state-${j.state}`}>{tJobState(j.state)}</span>
              </span>
            </div>
            <div className="detail-item">
              <span className="detail-label">{t('attempts_external_id')}</span>
              <span className="detail-val font-mono">{j.external_id}</span>
            </div>
            <div className="detail-item">
              <span className="detail-label">{t('attempts_made')}</span>
              <span className="detail-val font-mono">{j.attempts}</span>
            </div>
            {j.spooler_job_id && (
              <div className="detail-item col-span-2">
                <span className="detail-label">{t('spooler_label')} #{j.spooler_job_id}</span>
                <span className="detail-val">
                  {j.spooler_status ? t(`spooler_${j.spooler_status}`) : t('spooler_no_update')}
                  {j.spooler_updated_at && <> · <RelativeTime iso={j.spooler_updated_at} /></>}
                </span>
              </div>
            )}
            {j.last_error && (
              <div className="detail-item col-span-2">
                <span className="detail-label text-bad">{t('attempts_last_error')}</span>
                <span className="detail-val font-mono text-bad text-xs code-box">
                  {j.last_error}
                </span>
              </div>
            )}
            {j.state_detail && (
              <div className="detail-item col-span-2">
                <span className="detail-label">{t('job_state_detail_label')}</span>
                <span className="detail-val text-xs text-muted bg-panel-2 p-2 rounded-md border border-line">
                  {j.state_detail}
                </span>
              </div>
            )}
            {(j.state === 'sent_unknown' || j.state === 'spooled') && (
              <div className="col-span-2 p-3 bg-panel-2 rounded-md border border-amber-500/40 mb-2">
                <div className="font-semibold text-sm text-warn mb-1 flex items-center gap-1.5">
                  <AlertTriangle size={15} /> {t('sent_unknown_resolve_title')}
                </div>
                <p className="text-xs text-muted mb-2">
                  {t(j.windows_spooler ? 'spooler_resolve_desc' : 'sent_unknown_resolve_desc')}
                </p>
                <div className="flex items-center gap-2">
                  <button
                    className="btn btn-xs btn-primary"
                    onClick={() => onResolve(j.job_id, 'printed')}
                    disabled={resolving}
                  >
                    <CheckCircle2 size={12} /> {t('btn_resolve_printed')}
                  </button>
                  <button
                    className="btn btn-xs btn-danger"
                    onClick={() => onResolve(j.job_id, 'failed')}
                    disabled={resolving}
                  >
                    <XCircle size={12} /> {t('btn_resolve_failed')}
                  </button>
                </div>
              </div>
            )}
          </div>

          <h3>{t('attempts_log_title')}</h3>
          {loading ? (
            <div className="p-4 text-center text-muted">{t('loading')}</div>
          ) : attempts.length > 0 ? (
            <div className="table-responsive">
              <table className="data-table text-sm">
                <thead>
                  <tr>
                    <th>{t('th_attempt_no')}</th>
                    <th>{t('th_started')}</th>
                    <th>{t('th_duration')}</th>
                    <th>{t('th_result')}</th>
                    <th>{t('th_bytes_sent')}</th>
                    <th>{t('th_error_detail')}</th>
                  </tr>
                </thead>
                <tbody>
                  {attempts.map((a) => (
                    <tr key={a.id}>
                      <td className="font-mono font-medium">{a.attempt_no}</td>
                      <td className="text-muted font-mono text-xs">
                        {new Date(a.started_at).toLocaleTimeString()}
                      </td>
                      <td className="text-muted font-mono text-xs">
                        {a.finished_at
                          ? `${
                              new Date(a.finished_at).getTime() -
                              new Date(a.started_at).getTime()
                            }ms`
                          : t('in_flight')}
                      </td>
                      <td>
                        <span
                          className={`badge-pill ${
                            a.result === 'ok'
                              ? 'badge-ok'
                              : a.result === 'partial_write'
                              ? 'badge-danger'
                              : 'badge-warn'
                          }`}
                        >
                          {a.result}
                        </span>
                      </td>
                      <td className="font-mono text-xs">{a.bytes_sent} B</td>
                      <td className="font-mono text-xs text-bad">{a.error || '—'}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          ) : (
            <div className="empty-box">{t('no_attempts')}</div>
          )}
        </div>

        <div className="modal-footer">
          <button className="btn btn-secondary" onClick={onClose}>
            {t('close')}
          </button>
        </div>
      </div>
    </ModalBackdrop>
  );
};

function formatDuration(j: Job): string {
  if (!j.sent_at) return '—';
  const start = new Date(j.queued_at).getTime();
  const end = j.finished_at ? new Date(j.finished_at).getTime() : Date.now();
  const diff = end - start;
  if (diff < 1000) return `${diff}ms`;
  return `${(diff / 1000).toFixed(1)}s`;
}
