import React, { useMemo, useState } from 'react';
import { useApp } from '../context/AppContext';
import { useI18n } from '../i18n/context';
import { useToast } from '../components/Toast';
import type { NavTab } from '../navigation';
import {
  BookOpen,
  ExternalLink,
  Key,
  Copy,
  Check,
  ShieldAlert,
  ArrowRight,
} from 'lucide-react';

interface GuideViewProps {
  setTab: (tab: NavTab) => void;
}

type SubmitTab = 'zpl' | 'raw' | 'batch';

const CodeBlock: React.FC<{ code: string; copyLabel: string; copiedMsg: string }> = ({
  code,
  copyLabel,
  copiedMsg,
}) => {
  const { toast } = useToast();
  const [copied, setCopied] = useState(false);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
      toast(copiedMsg, 'success');
      setTimeout(() => setCopied(false), 1800);
    } catch {
      toast('Clipboard unavailable', 'warning');
    }
  };

  return (
    <div className="guide-code-wrap">
      <button type="button" className="btn btn-sm guide-copy-btn" onClick={handleCopy}>
        {copied ? <Check size={13} /> : <Copy size={13} />}
        <span>{copyLabel}</span>
      </button>
      <pre className="guide-code">{code}</pre>
    </div>
  );
};

export const GuideView: React.FC<GuideViewProps> = ({ setTab }) => {
  const { printers } = useApp();
  const { t } = useI18n();
  const { toast } = useToast();

  const defaultPrinterId = useMemo(() => {
    const usable = printers.find((p) => p.usable);
    return usable?.printer_id || printers[0]?.printer_id || 'wh1-pack-01';
  }, [printers]);

  const [selectedPrinter, setSelectedPrinter] = useState<string>('');
  const [submitTab, setSubmitTab] = useState<SubmitTab>('zpl');

  const printerId = selectedPrinter || defaultPrinterId;
  const baseUrl = window.location.origin;

  const copyBaseUrl = async () => {
    try {
      await navigator.clipboard.writeText(baseUrl);
      toast(t('guide_copied'), 'success');
    } catch {
      toast('Clipboard unavailable', 'warning');
    }
  };

  const authSnippet = `# CLI alternative (or issue in the System → API tokens page)
cpsctl token issue --client-id wms --ttl 365d

export CPS="${baseUrl}"
export TOKEN="<paste-client-token>"

# Verify token & check remaining expiry
curl -sS "$CPS/api/v1/auth/me" -H "Authorization: Bearer $TOKEN"`;

  const statusSnippet = `curl -sS "$CPS/api/v1/printers/status" \\
  -H "Authorization: Bearer $TOKEN"`;

  const submitSnippets: Record<SubmitTab, string> = {
    zpl: `curl -sS -X POST "$CPS/api/v1/jobs" \\
  -H "Authorization: Bearer $TOKEN" \\
  -H "Content-Type: application/json" \\
  -d '{
    "printer_id": "${printerId}",
    "external_id": "SO-10042-label",
    "zpl": "^XA^FO50,50^A0N,50,50^FDHello CPS^FS^XZ"
  }'`,
    raw: `curl -sS -X POST "$CPS/api/v1/jobs/raw?printer_id=${printerId}&external_id=SO-10042-pdf&format=pdf" \\
  -H "Authorization: Bearer $TOKEN" \\
  -H "Content-Type: application/pdf" \\
  --data-binary @label.pdf`,
    batch: `curl -sS -X POST "$CPS/api/v1/jobs/batch" \\
  -H "Authorization: Bearer $TOKEN" \\
  -H "Content-Type: application/json" \\
  -d '{
    "jobs": [
      {
        "printer_id": "${printerId}",
        "external_id": "SO-10042-box-1",
        "zpl": "^XA^FO50,50^A0N,50,50^FDBox 1/2^FS^XZ"
      },
      {
        "printer_id": "${printerId}",
        "external_id": "SO-10042-box-2",
        "zpl": "^XA^FO50,50^A0N,50,50^FDBox 2/2^FS^XZ"
      }
    ]
  }'`,
  };

  const trackSnippet = `# Poll single job
curl -sS "$CPS/api/v1/jobs/<job_id>" \\
  -H "Authorization: Bearer $TOKEN"

# Resolve a spooled or sent_unknown job after checking the queue and output
curl -sS -X POST "$CPS/api/v1/jobs/<job_id>/resolve" \\
  -H "Authorization: Bearer $TOKEN" \\
  -H "Content-Type: application/json" \\
  -d '{"resolution": "printed"}'`;

  return (
    <div className="view-container">
      <div className="view-header">
        <div>
          <h1 className="view-title">{t('guide_title')}</h1>
          <p className="view-subtitle">{t('guide_subtitle')}</p>
        </div>

        <div className="header-actions">
          <button type="button" className="btn btn-primary" onClick={() => setTab('tokens')}>
            <Key size={14} />
            <span>{t('guide_manage_tokens')}</span>
          </button>
          <a href="/docs/" target="_blank" rel="noreferrer" className="btn btn-secondary">
            <BookOpen size={14} />
            <span>{t('guide_open_docs')}</span>
            <ExternalLink size={12} />
          </a>
          <a href="/openapi.yaml" target="_blank" rel="noreferrer" className="btn btn-secondary">
            <span>{t('guide_openapi_yaml')}</span>
            <ExternalLink size={12} />
          </a>
          <a href="/openapi.json" target="_blank" rel="noreferrer" className="btn btn-secondary">
            <span>{t('guide_openapi_json')}</span>
            <ExternalLink size={12} />
          </a>
        </div>
      </div>

      {/* Live Environment Bar */}
      <div className="card mb-6">
        <div className="guide-env-bar">
          <div className="guide-env-field">
            <span className="text-xs text-muted">{t('guide_base_url')}</span>
            <div className="flex items-center gap-2 mt-1">
              <code className="guide-inline-code">{baseUrl}</code>
              <button
                type="button"
                className="btn btn-sm btn-icon"
                onClick={copyBaseUrl}
                title={t('guide_copy')}
              >
                <Copy size={13} />
              </button>
            </div>
          </div>

          <div className="guide-env-field">
            <label htmlFor="guide-printer-select" className="text-xs text-muted">
              {t('guide_target_printer')}
            </label>
            <div className="mt-1">
              {printers.length > 0 ? (
                <select
                  id="guide-printer-select"
                  className="guide-select"
                  value={printerId}
                  onChange={(e) => setSelectedPrinter(e.target.value)}
                >
                  {printers.map((p) => (
                    <option key={p.printer_id} value={p.printer_id}>
                      {p.printer_id}
                      {p.name ? ` — ${p.name}` : ''}
                      {p.usable ? '' : ' (not usable)'}
                    </option>
                  ))}
                </select>
              ) : (
                <code className="guide-inline-code">{t('guide_no_printers_placeholder')}</code>
              )}
            </div>
          </div>
        </div>
      </div>

      {/* Steps 1 & 2 */}
      <div className="grid grid-cols-1 md:grid-cols-2 gap-6 mb-6">
        <div className="card">
          <h2 className="card-title mb-2">{t('guide_step1_title')}</h2>
          <p className="text-sm text-muted mb-3">{t('guide_step1_desc')}</p>
          <CodeBlock
            code={authSnippet}
            copyLabel={t('guide_copy')}
            copiedMsg={t('guide_copied')}
          />
        </div>

        <div className="card">
          <h2 className="card-title mb-2">{t('guide_step2_title')}</h2>
          <p className="text-sm text-muted mb-3">{t('guide_step2_desc')}</p>
          <CodeBlock
            code={statusSnippet}
            copyLabel={t('guide_copy')}
            copiedMsg={t('guide_copied')}
          />
        </div>
      </div>

      {/* Step 3: Submit Job */}
      <div className="card mb-6">
        <div className="flex items-center justify-between flex-wrap gap-2 mb-2">
          <h2 className="card-title mb-0">{t('guide_step3_title')}</h2>
          <div className="guide-tabs">
            {(['zpl', 'raw', 'batch'] as SubmitTab[]).map((tab) => (
              <button
                key={tab}
                type="button"
                className={`btn btn-sm ${submitTab === tab ? 'btn-active' : ''}`}
                onClick={() => setSubmitTab(tab)}
              >
                {tab === 'zpl'
                  ? t('guide_tab_zpl')
                  : tab === 'raw'
                    ? t('guide_tab_raw')
                    : t('guide_tab_batch')}
              </button>
            ))}
          </div>
        </div>
        <p className="text-sm text-muted mb-3">{t('guide_step3_desc')}</p>
        <CodeBlock
          code={submitSnippets[submitTab]}
          copyLabel={t('guide_copy')}
          copiedMsg={t('guide_copied')}
        />
      </div>

      {/* Step 4: Lifecycle & Rules */}
      <div className="card mb-6">
        <h2 className="card-title mb-2">{t('guide_step4_title')}</h2>
        <p className="text-sm text-muted mb-3">{t('guide_step4_desc')}</p>

        <div className="guide-flow mb-4">
          <span className="badge-pill">queued</span>
          <ArrowRight size={14} className="text-muted" />
          <span className="badge-pill">sending</span>
          <ArrowRight size={14} className="text-muted" />
          <span className="badge-pill badge-ok">printed</span>
          <span className="text-muted">/</span>
          <span className="badge-pill">spooled</span>
          <span className="text-muted">/</span>
          <span className="badge-pill badge-warn">sent_unknown</span>
          <span className="text-muted">/</span>
          <span className="badge-pill badge-danger">failed</span>
        </div>

        <div className="alert-box alert-warn mb-4">
          <ShieldAlert size={16} style={{ flexShrink: 0 }} />
          <span>{t('guide_rule_unknown')}</span>
        </div>

        <ul className="guide-rules mb-4 text-sm text-muted space-y-2">
          <li>{t('guide_rule_retry')}</li>
          <li>{t('guide_rule_spooled')}</li>
          <li>{t('guide_rule_failed')}</li>
          <li>{t('guide_rule_no_channel')}</li>
        </ul>

        <CodeBlock
          code={trackSnippet}
          copyLabel={t('guide_copy')}
          copiedMsg={t('guide_copied')}
        />
      </div>

      {/* Common Errors */}
      <div className="card">
        <h2 className="card-title mb-3">{t('guide_errors_title')}</h2>
        <div className="table-responsive">
          <table className="data-table">
            <thead>
              <tr>
                <th>{t('guide_err_col_http')}</th>
                <th>{t('guide_err_col_code')}</th>
                <th>{t('guide_err_col_action')}</th>
              </tr>
            </thead>
            <tbody>
              <tr>
                <td className="font-mono">401</td>
                <td className="font-mono">unauthorized</td>
                <td className="text-muted">{t('guide_err_401')}</td>
              </tr>
              <tr>
                <td className="font-mono">403</td>
                <td className="font-mono">forbidden</td>
                <td className="text-muted">{t('guide_err_403')}</td>
              </tr>
              <tr>
                <td className="font-mono">404</td>
                <td className="font-mono">printer_not_found / job_not_found</td>
                <td className="text-muted">{t('guide_err_404')}</td>
              </tr>
              <tr>
                <td className="font-mono">409</td>
                <td className="font-mono">idempotency_conflict</td>
                <td className="text-muted">{t('guide_err_409_idem')}</td>
              </tr>
              <tr>
                <td className="font-mono">409</td>
                <td className="font-mono">printer_disabled</td>
                <td className="text-muted">{t('guide_err_409_disabled')}</td>
              </tr>
              <tr>
                <td className="font-mono">409</td>
                <td className="font-mono">printer_not_usable</td>
                <td className="text-muted">{t('guide_err_409_unusable')}</td>
              </tr>
              <tr>
                <td className="font-mono">422</td>
                <td className="font-mono">format_not_supported</td>
                <td className="text-muted">{t('guide_err_422_fmt')}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  );
};
