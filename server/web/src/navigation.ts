import {
  Activity, BookOpen, CodeXml, Cpu, Eye, FileText, KeyRound, LayoutDashboard,
  MonitorSmartphone, Printer, Radio, Server, Wrench,
} from 'lucide-react';

// The first page is the landing page for a section. Page IDs are public URL hashes.
export const sections = [
  {
    label: 'nav_overview', icon: LayoutDashboard,
    pages: [{ id: 'overview', icon: LayoutDashboard }],
  },
  {
    label: 'nav_printing', icon: Printer,
    pages: [
      { id: 'jobs', icon: FileText },
      { id: 'preview', icon: Eye },
    ],
  },
  {
    label: 'nav_devices', icon: MonitorSmartphone,
    pages: [
      { id: 'printers', icon: Printer },
      { id: 'agents', icon: Cpu },
      { id: 'discovery', icon: Radio },
    ],
  },
  {
    label: 'nav_system', icon: Server,
    pages: [
      { id: 'ops', icon: Activity },
      { id: 'tokens', icon: KeyRound },
    ],
  },
  {
    label: 'nav_guides', icon: BookOpen,
    pages: [
      { id: 'setup', icon: Wrench },
      { id: 'guide', icon: CodeXml },
    ],
  },
] as const;

export type NavTab = typeof sections[number]['pages'][number]['id'];

export function currentPage(): NavTab {
  const hash = window.location.hash.slice(1);
  for (const section of sections) {
    const page = section.pages.find(({ id }) => id === hash);
    if (page) return page.id;
  }
  return 'overview';
}
