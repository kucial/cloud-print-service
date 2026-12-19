import { useTestPrint } from '../components/useTestPrint';
import { useApp } from '../context/AppContext';
import { useEffect, useState } from 'react';
import { request } from '../api';
import { useI18n } from '../i18n/context';
import { Job } from '../types';

type Queue = { paused: boolean; items: Job[]; count: number };

export function AgentQueue({ id, printerIds }: { id: string; printerIds: string[] }) {
  const { printers } = useApp();
  const test = useTestPrint();
  const { t, tJobState } = useI18n();
  const [queue, setQueue] = useState<Queue>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const base = '/admin/agents/' + encodeURIComponent(id) + '/queue';
  useEffect(() => {
    if (busy) return;
    let active = true;
    let timer: number;
    async function refresh() {
      try {
        const result = await request<Queue>(base);
        if (active) setQueue(result);
      } catch (e) {
        if (active) setError(String(e));
      } finally {
        if (active) timer = window.setTimeout(refresh, 3000);
      }
    }
    refresh();
    return () => { active = false; window.clearTimeout(timer); };
  }, [base, busy]);

  async function act(action: string, job?: string) {
    const reason = job ? window.prompt(t('queue_reason')) : '';
    if (reason === null) return;
    setBusy(true);
    setError('');
    try {
      await request(base + '/' + (job ? encodeURIComponent(job) + '/' : '') + action,
        { method: 'POST', body: job ? { reason } : undefined });
    } catch (e) { setError(String(e)); }
    finally { setBusy(false); }
  }

  return <section aria-live="polite">
    <div className="view-header">
      <h2>{t('agent_queue')} · {id} {queue && '(' + queue.count + ')'}</h2>
      {queue && <button className="btn btn-secondary" disabled={busy}
        onClick={() => act(queue.paused ? 'resume' : 'pause')}>
        {t(queue.paused ? 'queue_resume' : 'queue_pause')}
      </button>}
    </div>
    {printers.filter(p => printerIds.includes(p.printer_id) && p.kind === 'label').map(p =>
      <div key={p.printer_id} className="view-header">
        <span>{p.name || p.printer_id}
          {p.formats?.length ? ' · ' + p.formats.join(' / ').toUpperCase() : ''}
          {p.media_width_mm && p.media_height_mm ? ' · ' + p.media_width_mm + ' × ' + p.media_height_mm + ' mm' : ''}
        </span>
        <button className="btn btn-secondary" disabled={!p.enabled || test.busy}
          onClick={() => test.send(p.printer_id)}>{t('btn_print_test_label')}</button>
      </div>)}
    {test.status}
    {error && <p role="alert">{error}</p>}
    {queue && (queue.count === 0 ? <p>{t('queue_empty')}</p> :
      <div className="table-responsive"><table className="data-table">
        <thead><tr><th>Job ID</th><th>{t('th_printers')}</th><th>{t('status')}</th><th>{t('actions')}</th></tr></thead>
        <tbody>{queue.items.map(j => <tr key={j.job_id}>
          <td>{j.job_id}</td><td>{j.printer_id}</td><td>{tJobState(j.state)}</td>
          <td>{(j.state === 'queued' || j.state === 'agent_queued') &&
            <button className="btn btn-xs btn-danger" disabled={busy}
              onClick={() => act('cancel', j.job_id)}>{t('queue_cancel')}</button>}</td>
        </tr>)}</tbody>
      </table></div>)}
  </section>;
}
