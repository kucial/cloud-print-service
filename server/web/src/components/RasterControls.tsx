import { useId } from 'react';
import type { RasterOptions } from '../api';
import { useI18n } from '../i18n/context';

export function RasterControls({ value, onChange }: {
  value: RasterOptions;
  onChange: (value: RasterOptions) => void;
}) {
  const { t } = useI18n();
  const id = useId();
  return <>
    <div className="preview-controls-grid mt-4">
      <div className="form-group mb-0">
        <label htmlFor={id + '-scale'}>{t('raster_sampling')}</label>
        <select id={id + '-scale'} value={value.supersampling ?? ''}
          onChange={e => onChange({ ...value, supersampling: Number(e.target.value) || undefined })}>
          <option value="">{t('raster_default')}</option>
          {[1, 2, 4].map(n => <option key={n} value={n}>{n}×</option>)}
        </select>
      </div>
      <div className="form-group mb-0">
        <label htmlFor={id + '-threshold'}>{t('raster_threshold')}</label>
        <input id={id + '-threshold'} type="number" min={1} max={255} step={1}
          placeholder={t('raster_default')} value={value.threshold ?? ''}
          onChange={e => onChange({ ...value, threshold: e.target.value === '' ? undefined : e.target.valueAsNumber })} />
      </div>
      <div className="form-group mb-0">
        <label htmlFor={id + '-hinting'}>{t('raster_hinting')}</label>
        <select id={id + '-hinting'} value={value.hinting ?? ''}
          onChange={e => onChange({ ...value, hinting: (e.target.value || undefined) as RasterOptions['hinting'] })}>
          <option value="">{t('raster_default')}</option>
          <option value="none">{t('raster_none')}</option>
          <option value="vertical">{t('raster_vertical')}</option>
          <option value="full">{t('raster_full')}</option>
          <option value="truetype">{t('raster_truetype')}</option>
        </select>
      </div>
    </div>
    <span className="text-xs text-muted">{t('raster_tip')}</span>
  </>;
}
