import React, { useState } from 'react';
import { Check, Copy } from 'lucide-react';
import { useI18n } from '../i18n/context';

// Works over both HTTPS (navigator.clipboard) and plain LAN HTTP (textarea fallback).
export async function copyText(text: string): Promise<boolean> {
  if (!text) return false;
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to execCommand fallback
  }
  try {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    ta.style.pointerEvents = 'none';
    document.body.appendChild(ta);
    ta.focus();
    ta.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}

export const CopyButton: React.FC<{
  text: string;
  label?: string;
  size?: number;
  className?: string;
  title?: string;
}> = ({ text, label, size = 12, className = '', title }) => {
  const { t } = useI18n();
  const [copied, setCopied] = useState(false);

  const handleClick = async (e: React.MouseEvent) => {
    e.stopPropagation();
    if (await copyText(text)) {
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    }
  };

  return (
    <button
      type="button"
      className={`btn btn-xs btn-secondary ${className}`.trim()}
      onClick={handleClick}
      title={title || (copied ? t('guide_copied') : t('copy'))}
      aria-label={title || t('copy')}
    >
      {copied ? <Check size={size} className="text-ok" /> : <Copy size={size} />}
      {label && <span>{copied ? t('guide_copied') : label}</span>}
    </button>
  );
};
