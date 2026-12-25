import { useState, useEffect, useMemo } from 'react';
import type { JobCapabilities, JobPriority, Category, FilenameConflictPolicy } from '../../types';
import { getCategories, resolveCapabilities } from '../../api';
import type { DestinationMode, ProxyChoice } from './downloadPolicy';

const nonEmptyLines = (text: string) =>
  text
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);

/**
 * @param categoriesVersion changes when the categories have to be read again
 * @param directEngine the chosen engine for plain links; it decides which options they support
 */
export function useDownloadComposer(categoriesVersion?: number, directEngine?: string) {
  const [inputText, setInputText] = useState('');
  const [isBatchMode, setIsBatchMode] = useState(false);
  const [showBasicOptions, setShowBasicOptions] = useState(false);
  const [showAdvancedOptions, setShowAdvancedOptions] = useState(false);

  const [priority, setPriority] = useState<JobPriority>('normal');
  const [destinationMode, setDestinationMode] = useState<DestinationMode>('default');
  const [selectedCategoryId, setSelectedCategoryId] = useState<string>('');
  const [customDestDir, setCustomDestDir] = useState<string>('');
  const [conflictPolicy, setConflictPolicy] = useState<'' | FilenameConflictPolicy>('');

  // Network & Advanced options state
  const [downloadLimitMiB, setDownloadLimitMiB] = useState('');
  const [uploadLimitMiB, setUploadLimitMiB] = useState('');
  const [proxyMode, setProxyMode] = useState<ProxyChoice>('');
  const [proxyProtocol, setProxyProtocol] = useState<'http' | 'https' | 'socks5'>('http');
  const [proxyHost, setProxyHost] = useState('');
  const [proxyPort, setProxyPort] = useState('');
  const [proxyUsername, setProxyUsername] = useState('');
  const [proxyPassword, setProxyPassword] = useState('');
  const [userAgent, setUserAgent] = useState('');
  const [headersRaw, setHeadersRaw] = useState('');
  const [maxAttempts, setMaxAttempts] = useState('');
  const [retryWaitSeconds, setRetryWaitSeconds] = useState('');
  const [connectTimeoutSeconds, setConnectTimeoutSeconds] = useState('');
  const [requestTimeoutSeconds, setRequestTimeoutSeconds] = useState('');
  const [split, setSplit] = useState('');
  const [maxConnectionsPerServer, setMaxConnectionsPerServer] = useState('');
  const [minSplitMiB, setMinSplitMiB] = useState('');
  const [trackersRaw, setTrackersRaw] = useState('');

  // Capabilities state & categories
  const [capabilities, setCapabilities] = useState<JobCapabilities | null>(null);
  const [capabilitiesLoading, setCapabilitiesLoading] = useState(false);
  const [categories, setCategories] = useState<Category[]>([]);

  useEffect(() => {
    let active = true;
    getCategories()
      .then((res) => {
        if (!active) return;
        setCategories(res);
        setSelectedCategoryId((current) => (res.some((category) => category.id === current) ? current : ''));
      })
      .catch(() => {});
    return () => {
      active = false;
    };
  }, [categoriesVersion]);

  // The box for one link shows and sends only the first line. The other links stay in the text.
  const [firstLine] = inputText.split('\n', 1);
  const sources = useMemo(
    () => nonEmptyLines(isBatchMode ? inputText : firstLine),
    [inputText, firstLine, isBatchMode],
  );
  const otherLines = isBatchMode ? '' : inputText.slice(firstLine.length + 1);
  const showSingleMode = () => {
    setInputText((current) => nonEmptyLines(current).join('\n'));
    setIsBatchMode(false);
  };

  const sourcesKey = sources.join('\n');

  // The options that all entered links support
  useEffect(() => {
    if (!sourcesKey) {
      setCapabilities(null);
      setCapabilitiesLoading(false);
      return;
    }

    let current = true;
    setCapabilitiesLoading(true);
    const timer = setTimeout(() => {
      resolveCapabilities(sourcesKey.split('\n'))
        .catch(() => null)
        .then((result) => {
          if (!current) return;
          setCapabilities(result);
          setCapabilitiesLoading(false);
        });
    }, 250);

    return () => {
      current = false;
      clearTimeout(timer);
    };
  }, [sourcesKey, directEngine]);

  return {
    inputText,
    setInputText,
    firstLine,
    otherLines,
    isBatchMode,
    setIsBatchMode,
    showSingleMode,
    showBasicOptions,
    setShowBasicOptions,
    showAdvancedOptions,
    setShowAdvancedOptions,
    priority,
    setPriority,
    destinationMode,
    setDestinationMode,
    selectedCategoryId,
    setSelectedCategoryId,
    customDestDir,
    setCustomDestDir,
    conflictPolicy,
    setConflictPolicy,
    downloadLimitMiB,
    setDownloadLimitMiB,
    uploadLimitMiB,
    setUploadLimitMiB,
    proxyMode,
    setProxyMode,
    proxyProtocol,
    setProxyProtocol,
    proxyHost,
    setProxyHost,
    proxyPort,
    setProxyPort,
    proxyUsername,
    setProxyUsername,
    proxyPassword,
    setProxyPassword,
    userAgent,
    setUserAgent,
    headersRaw,
    setHeadersRaw,
    maxAttempts,
    setMaxAttempts,
    retryWaitSeconds,
    setRetryWaitSeconds,
    connectTimeoutSeconds,
    setConnectTimeoutSeconds,
    requestTimeoutSeconds,
    setRequestTimeoutSeconds,
    split,
    setSplit,
    maxConnectionsPerServer,
    setMaxConnectionsPerServer,
    minSplitMiB,
    setMinSplitMiB,
    trackersRaw,
    setTrackersRaw,
    capabilities,
    capabilitiesLoading,
    categories,
    sources,
  };
}
