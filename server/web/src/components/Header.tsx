import React from 'react';
import { Languages, LogOut, Moon, Printer, RefreshCw, Sun } from 'lucide-react';
import { useApp } from '../context/AppContext';
import { useI18n } from '../i18n/context';
import { sections, type NavTab } from '../navigation';

export const Header: React.FC<{ currentTab: NavTab }> = ({ currentTab }) => {
  const {
    theme, toggleTheme, logout, autoRefresh, setAutoRefresh,
    sseConnected, refreshAll, loading, fleetStats,
  } = useApp();
  const { t, locale, toggleLocale } = useI18n();
  const active = sections.find(({ pages }) => pages.some(({ id }) => id === currentTab))!;
  const status = !autoRefresh ? 'paused' : sseConnected ? 'live' : 'polling';
  const fleetLabel = fleetStats.notUsable > 0
    ? t('section_needs_attention', { count: fleetStats.notUsable })
    : t(fleetStats.usable > 0 ? 'stat_all_healthy' : 'stat_none_registered');

  return (
    <header className="topbar">
      <div className="topbar-row">
        <a className="brand" href="#overview" aria-label={t('brand_title')} title={fleetLabel}>
          <span className="brand-mark">
            <Printer size={19} aria-hidden="true" />
            <span className={`dot ${fleetStats.notUsable > 0 ? 'bad' : fleetStats.usable > 0 ? 'ok' : ''}`} />
          </span>
          <span className="brand-text">{t('brand_title')}</span>
          <span className="brand-short" aria-hidden="true">CPS</span>
        </a>

        <nav className="nav-sections" aria-label={t('nav_primary')}>
          {sections.map(({ label, icon: Icon, pages }) => (
            <a
              key={label}
              className="nav-section"
              href={`#${pages[0].id}`}
              aria-current={label === active.label ? (pages.length === 1 ? 'page' : 'true') : undefined}
            >
              <Icon size={17} aria-hidden="true" />
              {t(label)}
            </a>
          ))}
        </nav>

        <div className="topbar-actions">
          <button
            type="button"
            className={`pill pill-btn pill-${status === 'polling' ? 'poll' : status}`}
            onClick={() => {
              setAutoRefresh(!autoRefresh);
              if (!autoRefresh) refreshAll();
            }}
            title={t(`status_${status}_tip`)}
            aria-pressed={autoRefresh}
          >
            <span className="pulse-dot" />
            {t(`status_${status}`)}
          </button>
          <button type="button" className="btn btn-icon" onClick={() => refreshAll()}
            disabled={loading} title={t('refresh_now')} aria-label={t('refresh_now')}>
            <RefreshCw size={16} className={loading ? 'spinning' : ''} />
          </button>
          <span className="action-divider" />
          <button type="button" className="btn btn-lang" onClick={toggleLocale}
            title={t('lang_switch')} aria-label={t('lang_switch')}>
            <Languages size={16} />
            <span className="lang-text">{locale === 'zh-Hans' ? '简中' : 'EN'}</span>
          </button>
          <button type="button" className="btn btn-icon" onClick={toggleTheme}
            title={t(theme === 'dark' ? 'theme_dark' : 'theme_light')}
            aria-label={t(theme === 'dark' ? 'theme_dark' : 'theme_light')}>
            {theme === 'dark' ? <Sun size={17} /> : <Moon size={17} />}
          </button>
          <button type="button" className="btn btn-icon btn-danger-hover" onClick={logout}
            title={t('sign_out')} aria-label={t('sign_out')}>
            <LogOut size={16} />
          </button>
        </div>
      </div>

      {active.pages.length > 1 && (
        <nav className="nav-pages" aria-label={t(active.label)}>
          {active.pages.map(({ id, icon: Icon }) => (
            <a key={id} className="nav-page" href={`#${id}`}
              aria-current={currentTab === id ? 'page' : undefined}>
              <Icon size={15} aria-hidden="true" />
              {t(`nav_${id}`)}
            </a>
          ))}
        </nav>
      )}
    </header>
  );
};
