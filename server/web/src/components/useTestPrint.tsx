import { useEffect, useRef, useState } from 'react';
import { api, request, type RasterOptions } from '../api';
import { useI18n } from '../i18n/context';
import { Job } from '../types';
import { useToast } from './Toast';

type Test = { job_id: string; state: Job['state']; label?: {
  language?: string; width_mm?: number; height_mm?: number;
} };

// Only poll the receipt. Repeating the POST could produce another physical label.
export function useTestPrint() {
  const { t, tJobState } = useI18n();
  const { toast } = useToast();
  const pending = useRef(false);
  const [busy, setBusy] = useState(false);
  const [test, setTest] = useState<Test>();
  const [job, setJob] = useState<Job>();
  const [error, setError] = useState('');

  async function send(id: string, fonts?: string[], options?: RasterOptions) {
    if (pending.current) return;
    pending.current = true;
    setBusy(true);
    setTest(undefined);
    setJob(undefined);
    setError('');
    try {
      const result: Test = await api.testPrint(id, fonts, options);
      setTest(result);
      toast(t('test_label_queued', { id: result.job_id }), 'success');
    } catch (e) {
      pending.current = false;
      setBusy(false);
      setError(String(e));
      toast(String(e), 'error');
    }
  }

  useEffect(() => {
    if (!test) return;
    let active = true;
    let timer: number;
    const end = Date.now() + 60000;
    async function poll(id: string) {
      try {
        const result = await request<Job>('/jobs/' + encodeURIComponent(id));
        if (!active) return;
        setJob(result);
        if (['queued', 'agent_queued', 'dispatching', 'sending', 'cancel_pending'].includes(result.state)) {
          if (Date.now() < end) {
            timer = window.setTimeout(() => poll(id), 1000);
            return;
          }
          setError(t('test_status_timeout'));
        }
      } catch (e) {
        if (!active) return;
        setError(String(e));
      }
      pending.current = false;
      setBusy(false);
    }
    timer = window.setTimeout(() => poll(test.job_id), 700);
    return () => { active = false; window.clearTimeout(timer); };
  }, [test]);

  const label = test?.label;
  const status = (test || error) && <p role="status">
    {test && <>{t('th_job_id')} <code>{test.job_id}</code>
      {label?.language && ' · ' + label.language.toUpperCase()}
      {label?.width_mm && label.height_mm ? ' · ' + label.width_mm + ' × ' + label.height_mm + ' mm' : ''}
      {' · '}<strong>{tJobState(job?.state ?? test.state)}</strong>
      {job?.spooler_job_id ? ' · Windows #' + job.spooler_job_id : ''}
      {job?.last_error && ' · ' + job.last_error}
    </>}
    {error && <span role="alert"> {error}</span>}
  </p>;
  return { send, busy, status };
}
