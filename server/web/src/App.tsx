import React, { useState, useEffect } from 'react';
import { useApp } from './context/AppContext';
import { useI18n } from './i18n/context';
import { api } from './api';
import { Header, NavTab } from './components/Header';
import { ExternalLink } from 'lucide-react';
import { Login } from './components/Login';
import { OverviewView } from './views/OverviewView';
import { PrintersView } from './views/PrintersView';
import { AgentsView } from './views/AgentsView';
import { DiscoveryView } from './views/DiscoveryView';
import { JobsView } from './views/JobsView';
import { TokensView } from './views/TokensView';
import { PreviewView } from './views/PreviewView';
import { OpsView } from './views/OpsView';
import { GuideView } from './views/GuideView';
import { SetupGuideView } from './views/SetupGuideView';

export const AppContent: React.FC = () => {
  const { isAuthenticated } = useApp();

  const getInitialTab = (): NavTab => {
    const hash = window.location.hash.replace('#', '') as NavTab;
    const validTabs: NavTab[] = [
      'overview',
      'printers',
      'agents',
      'discovery',
      'jobs',
      'tokens',
      'preview',
      'ops',
      'setup',
      'guide',
    ];
    return validTabs.includes(hash) ? hash : 'overview';
  };

  const [currentTab, setCurrentTab] = useState<NavTab>(getInitialTab);
  const [selectedPrinterId, setSelectedPrinterId] = useState<string | null>(null);
  const [serverVersion, setServerVersion] = useState<string>('');
  const { t } = useI18n();

  useEffect(() => {
    api
      .getHealthz()
      .then((res: any) => {
        if (res?.version) setServerVersion(String(res.version));
      })
      .catch(() => {});
  }, []);

  // Sync hash with tab
  useEffect(() => {
    const onHashChange = () => {
      const hash = window.location.hash.replace('#', '') as NavTab;
      const validTabs: NavTab[] = [
        'overview',
        'printers',
        'agents',
        'discovery',
        'jobs',
        'tokens',
        'preview',
        'ops',
        'setup',
        'guide',
      ];
      if (validTabs.includes(hash)) {
        setCurrentTab(hash);
      }
    };

    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, []);

  const handleTabChange = (tab: NavTab) => {
    setCurrentTab(tab);
    window.location.hash = tab;
  };

  const handleSelectPrinter = (id: string | null) => {
    setSelectedPrinterId(id);
    if (id) {
      handleTabChange('printers');
    }
  };

  if (!isAuthenticated) {
    return <Login />;
  }

  return (
    <div className="app-layout">
      <Header currentTab={currentTab} setTab={handleTabChange} />

      <main className="main-content">
        {currentTab === 'overview' && (
          <OverviewView setTab={handleTabChange} onSelectPrinter={handleSelectPrinter} />
        )}
        {currentTab === 'printers' && (
          <PrintersView
            selectedPrinterId={selectedPrinterId}
            onSelectPrinter={setSelectedPrinterId}
          />
        )}
        {currentTab === 'agents' && <AgentsView />}
        {currentTab === 'discovery' && <DiscoveryView />}
        {currentTab === 'jobs' && <JobsView />}
        {currentTab === 'tokens' && <TokensView />}
        {currentTab === 'preview' && <PreviewView />}
        {currentTab === 'ops' && <OpsView />}
        {currentTab === 'setup' && <SetupGuideView setTab={handleTabChange} />}
        {currentTab === 'guide' && <GuideView setTab={handleTabChange} />}
      </main>

      <footer className="app-footer">
        <span className="app-footer-brand">
          {t('brand_title')}
          {serverVersion && <span className="font-mono"> · {serverVersion}</span>}
        </span>
        <div className="app-footer-links">
          <a
            href="https://github.com/kucial/cloud-print-service"
            target="_blank"
            rel="noreferrer"
            className="link-subtle"
          >
            {t('about_github')} <ExternalLink size={11} />
          </a>
          <a
            href="https://kucial.github.io/cloud-print-service/"
            target="_blank"
            rel="noreferrer"
            className="link-subtle"
          >
            {t('about_project_page')} <ExternalLink size={11} />
          </a>
          <a href="/docs/" target="_blank" rel="noreferrer" className="link-subtle">
            {t('about_api_docs')} <ExternalLink size={11} />
          </a>
        </div>
      </footer>
    </div>
  );
};
