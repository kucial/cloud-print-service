import React, { useCallback, useState } from 'react';
import { AlertTriangle, CheckCircle2 } from 'lucide-react';
import { api, Diagnostics } from '../api';
import { useI18n } from '../i18n/context';
import { CopyButton } from './CopyButton';
import { useToast } from './Toast';

// Diagnostics state lives in a hook so the dialog's tab bar can own the Run button.
// onDone runs after each run: diagnostics may record verified facts on the printer.
export function useDiagnostics(printerId: string, onDone?: () => void) {
  const { toast } = useToast();
  const [result, setResult] = useState<Diagnostics | null>(null);
  const [running, setRunning] = useState(false);
  const run = useCallback(async () => {
    setRunning(true);
    try {
      setResult(await api.diagnostics(printerId));
      onDone?.();
    } catch (e: any) {
      toast(e.message || 'Diagnostics failed', 'error');
    } finally {
      setRunning(false);
    }
  }, [printerId, toast, onDone]);
  return { result, running, run };
}

// Asks the printer itself (~HI, ~HS, ^HH, ^HW) how it is set up and shows where that
// disagrees with the declared spec. Read-only: changes are made in the Edit tab.
export const DiagnosticsPanel: React.FC<{
  diag: ReturnType<typeof useDiagnostics>;
}> = ({ diag: state }) => {
  const { t } = useI18n();
  const diag = state.result;
  const c = diag?.config;
  const errorEntries = Object.entries(diag?.errors || {});
  const hasData = Boolean(diag && (diag.config || diag.identity || diag.status));
  const settingsEntries = Object.entries(c?.settings || {}).sort(([a], [b]) => a.localeCompare(b));

  const row = (label: string, value?: React.ReactNode) =>
    value === undefined || value === '' || value === null ? null : (
      <div className="detail-item">
        <span className="detail-label">{label}</span>
        <span className="detail-val font-mono text-sm">{value}</span>
      </div>
    );

  const fmtOffset = (n: number) => `${n >= 0 ? '+' : ''}${n} ${t('diag_dots')}`;
  const headWidthText =
    c?.dpi && c?.dpmm
      ? `${c.dpi} DPI (${c.dpmm} dpmm${
          c.print_head_dots ? ` · ${c.print_head_dots} ${t('diag_dots')}` : ''
        })`
      : undefined;
  const memoryText = [c?.ram, c?.flash].filter(Boolean).join(' · ') || undefined;
  const serialHwText = [c?.serial_number || diag?.identity?.serial, c?.hardware_id]
    .filter(Boolean)
    .join(' · ') || undefined;
  const powerHeadText = [c?.media_power_up, c?.head_close].filter(Boolean).join(' / ') || undefined;
  const rtcText = [c?.rtc_date, c?.rtc_time].filter(Boolean).join(' ') || undefined;
  const rfidZbiText = [
    c?.rfid_ready ? `RFID: ${c.rfid_ready}` : '',
    c?.zbi ? `ZBI: ${c.zbi}` : '',
  ]
    .filter(Boolean)
    .join(' · ') || undefined;

  return (
    <div>
      <p className="text-muted text-xs">{t('diag_hint')}</p>
      {!diag && (
        <p className="text-muted text-sm mt-2">{state.running ? t('diag_running') : '—'}</p>
      )}

      {diag && (
        <>
          <div className="flex items-center justify-end gap-2 mt-2">
            {diag.raw_config && (
              <CopyButton
                text={diag.raw_config.replace(/[\u0002\u0003]/g, '')}
                label={t('diag_raw')}
              />
            )}
            <CopyButton text={JSON.stringify(diag, null, 2)} label="JSON" />
          </div>
          <div className="mt-2 flex flex-col gap-1">
            {diag.warnings.length === 0 && errorEntries.length === 0 && hasData && (
              <span className="badge-pill badge-ok text-xs">
                <CheckCircle2 size={12} /> {t('diag_no_warnings')}
              </span>
            )}
            {diag.warnings.map((w) => (
              <span key={w.code} className="badge-pill badge-warn text-xs">
                <AlertTriangle size={12} /> {w.message}
              </span>
            ))}
            {(diag.recorded || []).map((r) => (
              <span key={r} className="badge-pill badge-ok text-xs">
                <CheckCircle2 size={12} /> {t('diag_recorded', { what: r })}
              </span>
            ))}
            {errorEntries.map(([q, err]) => (
              <span key={q} className="badge-pill badge-danger text-xs">
                {t('diag_query_failed', { q, err })}
              </span>
            ))}
          </div>

          {(diag.identity || c) && (
            <>
              <h4 className="text-xs text-muted font-semibold uppercase tracking-wide mt-4 mb-1">
                {t('diag_sec_hardware')}
              </h4>
              <div className="detail-grid">
                {row(
                  t('diag_firmware'),
                  [diag.identity?.model, diag.identity?.firmware || c?.firmware]
                    .filter(Boolean)
                    .join(' · ') || undefined,
                )}
                {row(t('dpi_label'), headWidthText)}
                {row(t('diag_memory'), memoryText)}
                {row(t('diag_serial_hw'), serialHwText)}
                {c && row(t('diag_language'), c.language)}
                {c && row(t('diag_head_usage'), c.head_usage)}
                {row(t('diag_rtc'), rtcText)}
                {row(t('diag_rfid_zbi'), rfidZbiText)}
              </div>
            </>
          )}

          {c && (
            <>
              <h4 className="text-xs text-muted font-semibold uppercase tracking-wide mt-4 mb-1">
                {t('diag_sec_media')}
              </h4>
              <div className="detail-grid">
                {c.print_width_dots
                  ? row(
                      t('diag_print_width'),
                      `${c.print_width_mm} mm (${c.print_width_dots} ${t('diag_dots')})`,
                    )
                  : null}
                {c.label_length_dots
                  ? row(
                      t('diag_label_pitch'),
                      `${c.label_length_mm} mm (${c.label_length_dots} ${t('diag_dots')})`,
                    )
                  : null}
                {row(t('diag_max_length'), c.max_length)}
                {row(t('diag_label_top'), fmtOffset(c.label_top_dots))}
                {row(t('diag_left_shift'), fmtOffset(c.left_position_dots))}
                {row(t('diag_tear_off'), c.tear_off)}
              </div>

              <h4 className="text-xs text-muted font-semibold uppercase tracking-wide mt-4 mb-1">
                {t('diag_sec_print')}
              </h4>
              <div className="detail-grid">
                {row(
                  t('diag_media'),
                  [c.media_type, c.print_method, c.print_mode].filter(Boolean).join(' · ') ||
                    undefined,
                )}
                {row(t('diag_sensor'), c.sensor_type)}
                {row(
                  t('diag_darkness_speed'),
                  [c.darkness, c.print_speed].filter(Boolean).join(' · ') || undefined,
                )}
                {row(t('diag_power_head'), powerHeadText)}
                {row(t('diag_reprint'), c.reprint_mode)}
              </div>
            </>
          )}

          <div className="detail-grid mt-3">
            {row(
              t('diag_cjk_fonts'),
              diag.cjk_fonts?.length ? (
                <span className="flex flex-wrap gap-1">
                  {diag.cjk_fonts.map((f) => (
                    <span key={f.name} className="badge-pill text-xs font-mono">
                      {f.name}
                    </span>
                  ))}
                </span>
              ) : (
                t('diag_none')
              ),
            )}
          </div>

          {settingsEntries.length > 0 && (
            <details className="mt-3">
              <summary className="text-xs text-muted cursor-pointer">
                {t('diag_all_settings', { count: settingsEntries.length })}
              </summary>
              <div className="detail-grid mt-2">
                {settingsEntries.map(([k, v]) => (
                  <div key={k} className="detail-item">
                    <span className="detail-label">{k}</span>
                    <span className="detail-val font-mono text-xs">{v}</span>
                  </div>
                ))}
              </div>
            </details>
          )}

          {diag.raw_config && (
            <details className="mt-2">
              <summary className="text-xs text-muted cursor-pointer">{t('diag_raw')}</summary>
              <div className="flex justify-end mt-1">
                <CopyButton
                  text={diag.raw_config.replace(/[\u0002\u0003]/g, '')}
                  label={t('copy')}
                />
              </div>
              <pre className="code-box text-xs mt-1" style={{ whiteSpace: 'pre', overflowX: 'auto' }}>
                {diag.raw_config.replace(/[\u0002\u0003]/g, '')}
              </pre>
            </details>
          )}
        </>
      )}
    </div>
  );
};
