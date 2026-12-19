import React, { useState } from 'react';
import { useI18n } from '../i18n/context';
import { CopyButton } from '../components/CopyButton';
import { NavTab } from '../components/Header';
import { Cpu, Radio, Eye, ShieldAlert } from 'lucide-react';

interface SetupGuideViewProps {
  setTab: (tab: NavTab) => void;
}

type AgentPlatformTab = 'win_svc' | 'win_gui' | 'linux';

const CodeBlock: React.FC<{ code: string }> = ({ code }) => {
  const { t } = useI18n();
  return (
    <div className="guide-code-wrap">
      <CopyButton text={code} label={t('guide_copy')} className="guide-copy-btn" />
      <pre className="guide-code">{code}</pre>
    </div>
  );
};

export const SetupGuideView: React.FC<SetupGuideViewProps> = ({ setTab }) => {
  const { t } = useI18n();
  const [agentTab, setAgentTab] = useState<AgentPlatformTab>('win_svc');

  const baseUrl = window.location.origin;

  const lanConfigSnippet = `{
  "printers": [
    {
      "printer_id": "wh1-pack-01",
      "name": "Packing Station 1",
      "site": "wh1",
      "driver": "zebra9100",
      "host": "192.168.10.21",
      "port": 9100,
      "paper_size": "100x150mm",
      "enabled": true
    }
  ]
}`;

  const agentId = { win_svc: 'win7-pack01', win_gui: 'pc7-pack01', linux: 'pack-pi-01' }[agentTab];
  const enrollCommand = `cpsctl agent enroll --url "${baseUrl}" --site wh1 --id ${agentId}`;
  const agentSnippets: Record<AgentPlatformTab, string> = {
    win_svc: `.\\cps-agent.exe -server "${baseUrl}" -enroll "<one-time-token>" -id ${agentId} -site wh1 -install`,
    win_gui: t('setup_gui_fields', { url: baseUrl, id: agentId }),
    linux: `cps-agent -server "${baseUrl}" -enroll "<one-time-token>" -id ${agentId} -site wh1 -config ./agent.json`,
  };

  const spoolerSnippet = `{
  "server_url": "${baseUrl}",
  "agent_id": "win7-pack01",
  "site": "wh1",
  "windows_backend": "spooler",
  "windows_queues": [
    { "name": "ZDesigner 105SL 300DPI", "format": "zpl+epl", "media_width_mm": 60, "media_height_mm": 40, "dpi": 203 },
    { "name": "Legacy Labels", "format": "epl" }
  ],
  "spool_timeout_seconds": 5,
  "spool_transfer_timeout_seconds": 60
}`;

  const directUSBSnippet = `{
  "server_url": "${baseUrl}",
  "agent_id": "win7-pack01",
  "site": "wh1",
  "windows_backend": "direct_usb"
}`;

  const previewFontsSnippet = `{
  "render": {
    "backend": "auto",
    "default_font": "simhei",
    "fonts": [
      {
        "id": "simhei",
        "label": "SimHei",
        "path": "/etc/cps/fonts/SimHei.ttf",
        "printer_names": ["E:SIMHEI.TTF", "E:NOTOSANS.TTF"]
      }
    ]
  }
}`;

  const backupCommand = `sqlite3 /var/lib/cps/cps.db ".backup '/backups/cps-$(date +%F).db'"`;

  return (
    <div className="view-container">
      <div className="view-header">
        <div>
          <h1 className="view-title">{t('setup_title')}</h1>
          <p className="view-subtitle">{t('setup_subtitle')}</p>
        </div>

        <div className="header-actions">
          <button type="button" className="btn btn-primary" onClick={() => setTab('agents')}>
            <Cpu size={14} />
            <span>{t('setup_open_agents')}</span>
          </button>
          <button type="button" className="btn btn-secondary" onClick={() => setTab('discovery')}>
            <Radio size={14} />
            <span>{t('setup_open_discovery')}</span>
          </button>
          <button type="button" className="btn btn-secondary" onClick={() => setTab('preview')}>
            <Eye size={14} />
            <span>{t('setup_open_preview')}</span>
          </button>
        </div>
      </div>

      {/* Live Server URL Bar */}
      <div className="card mb-6">
        <div className="guide-env-bar">
          <div className="guide-env-field">
            <span className="text-xs text-muted">{t('setup_server_url')}</span>
            <div className="flex items-center gap-2 mt-1">
              <code className="guide-inline-code">{baseUrl}</code>
              <CopyButton text={baseUrl} />
            </div>
          </div>
          <div className="guide-env-field">
            <span className="text-xs text-muted">{t('setup_data_note_label')}</span>
            <div className="text-sm mt-1">{t('setup_data_note')}</div>
          </div>
        </div>
      </div>

      {/* Step 1: Network Printers */}
      <div className="card mb-6">
        <h2 className="card-title mb-2">{t('setup_step1_title')}</h2>
        <p className="text-sm text-muted mb-3">{t('setup_step1_desc')}</p>
        <CodeBlock code={lanConfigSnippet} />
      </div>

      {/* Step 2: Edge Agent */}
      <div className="card mb-6">
        <div className="flex items-center justify-between flex-wrap gap-2 mb-3">
          <h2 className="card-title mb-0">{t('setup_step2_title')}</h2>
          <div className="guide-tabs">
            {(['win_svc', 'win_gui', 'linux'] as AgentPlatformTab[]).map((tabKey) => (
              <button
                key={tabKey}
                type="button"
                className={`btn btn-sm ${agentTab === tabKey ? 'btn-primary' : 'btn-secondary'}`}
                aria-pressed={agentTab === tabKey}
                onClick={() => setAgentTab(tabKey)}
              >
                {t(`setup_tab_${tabKey}`)}
              </button>
            ))}
          </div>
        </div>
        <p className="text-sm text-muted mb-3">{t('setup_step2_desc')}</p>
        <p className="text-sm mb-2">{t('setup_issue_token')}</p>
        <CodeBlock key={agentTab + '-enroll'} code={enrollCommand} />
        <p className="text-sm mt-3 mb-2">{t(`setup_run_${agentTab}`)}</p>
        <CodeBlock key={agentTab} code={agentSnippets[agentTab]} />
      </div>

      {/* Step 3: Windows Local Queue & Backend */}
      <div className="card mb-6">
        <h2 className="card-title mb-2">{t('setup_step3_title')}</h2>
        <p className="text-sm text-muted mb-3">{t('setup_step3_desc')}</p>
        <ul className="guide-rules mb-4 text-sm text-muted space-y-2">
          <li>{t('setup_spooler_rule1')}</li>
          <li>{t('setup_spooler_rule2')}</li>
          <li>{t('setup_spooler_rule3')}</li>
        </ul>
        <p className="text-sm mb-2">{t('setup_spooler_example')}</p>
        <CodeBlock code={spoolerSnippet} />
        <p className="text-sm mt-3 mb-2">{t('setup_direct_usb_example')}</p>
        <CodeBlock code={directUSBSnippet} />
      </div>

      {/* Step 4: Preview Fonts */}
      <div className="card mb-6">
        <h2 className="card-title mb-2">{t('setup_step4_title')}</h2>
        <p className="text-sm text-muted mb-3">{t('setup_step4_desc')}</p>
        <CodeBlock code={previewFontsSnippet} />
      </div>

      {/* Step 5: Upgrading */}
      <div className="card mb-6">
        <h2 className="card-title mb-2">{t('setup_step5_title')}</h2>
        <p className="text-sm text-muted mb-3">{t('setup_step5_desc')}</p>
        <div className="alert-box alert-warn mb-4">
          <ShieldAlert size={16} style={{ flexShrink: 0 }} />
          <span>{t('setup_upgrade_warning')}</span>
        </div>
        <CodeBlock code={backupCommand} />
        <p className="text-sm text-muted mt-3">{t('setup_upgrade_windows')}</p>
      </div>
    </div>
  );
};
