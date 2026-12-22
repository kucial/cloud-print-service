import React, { useState } from 'react';
import { useApp } from '../context/AppContext';
import { useI18n } from '../i18n/context';
import { AgentQueue } from './AgentQueue';
import { api } from '../api';
import { useToast } from '../components/Toast';
import { agentSetupCommands } from '../agentSetup';
import { CopyButton } from '../components/CopyButton';
import { ModalBackdrop } from '../components/ModalBackdrop';
import { RelativeTime } from '../components/RelativeTime';
import { AgentEnrollResponse } from '../types';
import { Trash2, RotateCw, CheckCircle2, AlertTriangle, Plus, KeyRound, X, ShieldAlert } from 'lucide-react';

export const AgentsView: React.FC = () => {
  const { agents, refreshAgents } = useApp();
  const { t } = useI18n();
  const { toast } = useToast();
  const [selected, select] = useState('');
  const [loading, setLoading] = useState(false);
  const [enrolling, setEnrolling] = useState(false);

  const handleRemove = async (agentId: string) => {
    if (!confirm(t('confirm_remove_agent', { id: agentId }))) {
      return;
    }

    try {
      await api.removeAgent(agentId);
      await refreshAgents();
      toast(t('agent_removed', { id: agentId }), 'success');
    } catch (e: any) {
      toast(e.message || 'Failed to remove agent', 'error');
    }
  };

  const isHealthy = (lastSeen?: string) => {
    if (!lastSeen) return false;
    const diff = (Date.now() - new Date(lastSeen).getTime()) / 1000;
    return diff < 60; // seen within 60s
  };

  return (
    <div className="view-container">
      <div className="view-header">
        <div>
          <h1 className="view-title">{t('agents_title')}</h1>
          <p className="view-subtitle">{t('agents_subtitle')}</p>
        </div>

        <div className="header-actions">
          <button
            className="btn btn-secondary"
            onClick={async () => {
              setLoading(true);
              await refreshAgents();
              setLoading(false);
            }}
            disabled={loading}
          >
            <RotateCw size={14} className={loading ? 'spinning' : ''} />
            <span>{t('refresh')}</span>
          </button>
          <button className="btn btn-primary" onClick={() => setEnrolling(true)}>
            <Plus size={14} />
            <span>{t('btn_enroll_agent')}</span>
          </button>
        </div>
      </div>

      <div className="table-responsive">
        <table className="data-table">
          <thead>
            <tr>
              <th>{t('th_agent_id')}</th>
              <th>{t('th_site')}</th>
              <th>{t('th_hostname')}</th>
              <th>{t('th_os')}</th>
              <th>{t('th_version')}</th>
              <th>{t('th_local_address')}</th>
              <th>{t('th_printers')}</th>
              <th>{t('status')}</th>
              <th>{t('th_last_seen')}</th>
              <th>{t('actions')}</th>
            </tr>
          </thead>
          <tbody>
            {agents.length > 0 ? (
              agents.map((a) => {
                const healthy = isHealthy(a.last_seen);
                return (
                  <tr key={a.id}>
                    <td className="font-mono font-medium">{a.id}</td>
                    <td>{a.site || '—'}</td>
                    <td className="font-mono text-sm text-muted">{a.hostname || '—'}</td>
                    <td className="font-mono text-sm text-muted">{a.os || '—'}</td>
                    <td className="font-mono text-sm">{a.version || 'dev'}</td>
                    <td className="font-mono text-sm">{a.agent_addr || '—'}</td>
                    <td>
                      <span className="badge-pill font-mono">{a.printers?.length || 0}</span>
                    </td>
                    <td>
                      {healthy ? (
                        <span className="badge-pill badge-ok">
                          <CheckCircle2 size={12} /> {t('agent_healthy')}
                        </span>
                      ) : (
                        <span className="badge-pill badge-danger">
                          <AlertTriangle size={12} /> {t('agent_stale')}
                        </span>
                      )}
                    </td>
                    <td className="text-muted text-sm"><RelativeTime iso={a.last_seen} /></td>
                    <td>
                      {a.local_queue && <button
                        className="btn btn-xs btn-secondary"
                        onClick={() => select(selected === a.id ? '' : a.id)}
                        aria-expanded={selected === a.id}
                      >{t('agent_queue')}</button>}
                      <button className="btn btn-xs btn-danger"
                        onClick={() => handleRemove(a.id)}
                        title={t('btn_remove')}
                      >
                        <Trash2 size={12} /> {t('btn_remove')}
                      </button>
                    </td>
                  </tr>
                );
              })
            ) : (
              <tr>
                <td colSpan={10} className="text-center text-muted py-6">
                  {t('no_agents')}
                  <br />
                  <code className="text-xs mt-2 inline-block">
                    cpsctl agent enroll
                  </code>
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </div>
      {selected && <AgentQueue key={selected} id={selected} printerIds={agents.find(a => a.id === selected)?.printers ?? []} />}

      {enrolling && <EnrollModal onClose={() => { setEnrolling(false); refreshAgents(); }} />}
    </div>
  );
};

// EnrollModal issues a one-time agent enrollment token (POST /admin/agents/enroll), the
// panel's equivalent of `cpsctl agent enroll`, and shows it once with ready-to-paste
// commands for each kind of host.
const EnrollModal: React.FC<{ onClose: () => void }> = ({ onClose }) => {
  const { t } = useI18n();
  const { toast } = useToast();
  const [platform, setPlatform] = useState<'win_gui' | 'win_svc' | 'linux' | 'router'>('win_gui');
  const [server, setServer] = useState(window.location.origin);
  const [submitting, setSubmitting] = useState(false);
  const [issued, setIssued] = useState<AgentEnrollResponse | null>(null);

  const issueToken = async () => {
    if (submitting) return;
    setSubmitting(true);
    try {
      setIssued(await api.enrollAgent());
    } catch (err: any) {
      toast(err.message || 'Failed to create enrollment token', 'error');
    } finally {
      setSubmitting(false);
    }
  };

  const address = server.trim().replace(/\/+$/, '');
  // Only interpolate a simple HTTP(S) server address into shell commands.
  const validAddress = /^https?:\/\/(?:[a-z0-9._-]+|\[[a-f0-9:]+\])(?::\d+)?(?:\/[a-z0-9._~-]+)*$/i.test(address);
  const commands = agentSetupCommands(address);

  return (
    <ModalBackdrop onClose={() => { if (!submitting) onClose(); }}>
      <div className={issued ? 'modal-card modal-lg' : 'modal-card'} role="dialog" aria-modal="true" aria-labelledby="enroll-title">
        <div className="modal-header">
          <div className="modal-title-wrap">
            <KeyRound size={18} className={issued ? 'text-ok' : 'text-accent'} />
            <h2 id="enroll-title">{t(issued ? 'enroll_done_title' : 'enroll_title')}</h2>
          </div>
          <button className="modal-close-btn" onClick={onClose} disabled={submitting} aria-label={t('close')}>
            <X size={16} />
          </button>
        </div>
        <div className="modal-body">
          {!issued ? (
            <>
              <p className="text-sm">{t('enroll_intro')}</p>
              <p className="text-sm text-muted mt-2">{t('enroll_identity_hint')}</p>
            </>
          ) : (
            <>
              <div className="form-group">
                <label>{t('enroll_token_label')}</label>
                <CopyBox text={issued.token} />
              </div>
              <div className="alert-box alert-warn mt-2">
                <ShieldAlert size={16} style={{ flexShrink: 0 }} />
                <span>{t('enroll_one_time_warn', {
                  expires: issued.expires ? new Date(issued.expires).toLocaleString() : t('never'),
                })}</span>
              </div>
              <div className="form-group mt-3">
                <label htmlFor="enroll-server">{t('enroll_server_label')}</label>
                <input id="enroll-server" type="url" value={server} aria-invalid={!validAddress}
                  onChange={(e) => setServer(e.target.value)} />
                <p className="text-muted text-xs mt-2">{t(validAddress ? 'enroll_server_hint' : 'enroll_server_invalid')}</p>
              </div>
              <div className="guide-tabs mt-4">
                {(['win_gui', 'win_svc', 'linux', 'router'] as const).map((tab) => (
                  <button key={tab} type="button" aria-pressed={platform === tab}
                    className={`btn btn-sm ${platform === tab ? 'btn-primary' : 'btn-secondary'}`}
                    onClick={() => setPlatform(tab)}>
                    {t(`setup_tab_${tab}`)}
                  </button>
                ))}
              </div>
              <p className="text-sm mt-3 mb-2">{t(`setup_run_${platform}`)}</p>
              {validAddress && platform !== 'win_gui' && (
                <CopyBox key={platform + address} text={platform === 'router'
                  ? `/jffs/cps-agent/cps-agent.sh enroll "${address}" ${issued.token}`
                  : commands[platform]} />
              )}
            </>
          )}
        </div>
        <div className="modal-footer">
          {issued ? (
            <button className="btn btn-primary" onClick={onClose}>{t('btn_done')}</button>
          ) : (
            <>
              <button className="btn btn-secondary" disabled={submitting} onClick={onClose}>{t('cancel')}</button>
              <button className="btn btn-primary" disabled={submitting} onClick={issueToken}>
                <KeyRound size={14} /> {t(submitting ? 'btn_generating' : 'btn_create_enroll_token')}
              </button>
            </>
          )}
        </div>
      </div>
    </ModalBackdrop>
  );
};

const CopyBox: React.FC<{ text: string }> = ({ text }) => {
  const { t } = useI18n();
  return (
    <div className="secret-box">
      <code style={{ whiteSpace: 'pre-wrap' }}>{text}</code>
      <CopyButton text={text} label={t('copy')} className="btn-copy" size={14} />
    </div>
  );
};
