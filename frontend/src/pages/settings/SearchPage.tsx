import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/button';
import { Switch } from '@/components/ui/switch';
import { toast } from '@/components/ui/toast';
import { ErrorState, LoadingState } from '@/components/common/States';
import { useErrorMessage } from '@/hooks/useErrorMessage';
import { fetchSearchIndex, reindexSearch, searchKeys } from '@/features/search/api';
import {
  fetchSettings,
  settingsKeys,
  updateSettings,
  type SettingsUpdate,
} from '@/features/settings/api';
import { MetricCard } from '@/features/settings/MetricCard';
import { NumberField } from '@/features/settings/NumberField';
import {
  SettingsDivider,
  SettingsRow,
  SettingsSection,
} from '@/features/settings/SettingsSection';

interface SearchFormState {
  autoLocalConcurrency: boolean;
  searchConcurrency: number;
  indexBatchSize: number;
}

export function SearchSettingsPage() {
  const { t, i18n } = useTranslation();
  const queryClient = useQueryClient();
  const message = useErrorMessage();
  const query = useQuery({ queryKey: settingsKeys.detail, queryFn: fetchSettings });
  const indexQuery = useQuery({
    queryKey: searchKeys.index,
    queryFn: fetchSearchIndex,
  });
  const [form, setForm] = useState<SearchFormState>({
    autoLocalConcurrency: true,
    searchConcurrency: 1,
    indexBatchSize: 50,
  });

  useEffect(() => {
    if (!query.data) return;
    setForm({
      autoLocalConcurrency: query.data.autoLocalConcurrency,
      searchConcurrency: query.data.searchConcurrency,
      indexBatchSize: query.data.indexBatchSize,
    });
  }, [query.data]);

  const save = useMutation({
    mutationFn: (body: SettingsUpdate) => updateSettings(body),
    onSuccess: (updated) => {
      queryClient.setQueryData(settingsKeys.detail, updated);
      toast(t('settings.searchIndex.saved'));
    },
    onError: (saveError) =>
      toast(t('common.saveFailed'), {
        description: message(saveError),
        variant: 'destructive',
      }),
  });

  const update = <K extends keyof SearchFormState>(key: K, value: SearchFormState[K]) => {
    setForm((previous) => ({ ...previous, [key]: value }));
  };

  const rebuild = useMutation({
    mutationFn: reindexSearch,
    onSuccess: () => toast(t('settings.searchIndex.rebuildStarted')),
    onError: (error) =>
      toast(t('settings.searchIndex.rebuildFailed'), {
        description: message(error),
        variant: 'destructive',
      }),
  });

  if (query.isPending) return <LoadingState />;
  if (query.isError) return <ErrorState error={query.error} onRetry={() => void query.refetch()} />;

  const settings = query.data;
  const index = indexQuery.data;
  const indexAvailable = index?.available === true;

  const submit = () => {
    if (form.searchConcurrency < 1 || form.searchConcurrency > 8) {
      toast(t('common.saveFailed'), {
        description: `${t('settings.searchIndex.searchConcurrency')}: 1–8`,
        variant: 'destructive',
      });
      return;
    }
    if (form.indexBatchSize < 10 || form.indexBatchSize > 500) {
      toast(t('common.saveFailed'), {
        description: `${t('settings.searchIndex.indexBatchSize')}: 10–500`,
        variant: 'destructive',
      });
      return;
    }
    save.mutate({
      autoLocalConcurrency: form.autoLocalConcurrency,
      searchConcurrency: form.searchConcurrency,
      indexBatchSize: form.indexBatchSize,
    });
  };

  return (
    <div>
      <SettingsSection
        title={t('settings.searchIndex.overview')}
        description={
          indexAvailable
            ? t('settings.searchIndex.overviewHint')
            : t('settings.searchIndex.unavailable')
        }
      >
        <div className="grid gap-2 sm:grid-cols-3">
          <MetricCard
            label={t('settings.searchIndex.driver')}
            value={index ? (index.driver === 'bleve' ? 'Bleve' : index.driver) : '—'}
          />
          <MetricCard
            label={t('settings.searchIndex.indexVersion')}
            value={index ? String(index.mappingVersion) : '—'}
          />
          <MetricCard
            label={t('settings.searchIndex.indexedDocuments')}
            value={
              indexAvailable
                ? new Intl.NumberFormat(i18n.language).format(index.documentCount)
                : '—'
            }
          />
        </div>
        <div className="mt-4 flex justify-end">
          <Button
            type="button"
            variant="outline"
            onClick={() => rebuild.mutate()}
            disabled={!indexAvailable || rebuild.isPending}
          >
            {t('settings.searchIndex.rebuild')}
          </Button>
        </div>
      </SettingsSection>

      <SettingsDivider />

      <SettingsSection
        title={t('settings.searchIndex.sizing')}
        description={t('settings.searchIndex.sizingHint')}
      >
        <SettingsRow
          htmlFor="search-auto-local"
          title={t('settings.searchIndex.autoLocal')}
          description={t('settings.searchIndex.autoLocalHint')}
          control={
            <Switch
              id="search-auto-local"
              checked={form.autoLocalConcurrency}
              onCheckedChange={(enabled) => update('autoLocalConcurrency', enabled)}
            />
          }
        />
        <div className="mt-2 grid gap-3 sm:grid-cols-2">
          <NumberField
            id="search-concurrency"
            label={t('settings.searchIndex.searchConcurrency')}
            value={
              form.autoLocalConcurrency
                ? settings.concurrency.searchConcurrency
                : form.searchConcurrency
            }
            min={1}
            max={8}
            disabled={form.autoLocalConcurrency}
            onChange={(value) => update('searchConcurrency', value)}
          />
          <NumberField
            id="search-index-batch"
            label={t('settings.searchIndex.indexBatchSize')}
            value={
              form.autoLocalConcurrency
                ? settings.concurrency.indexBatchSize
                : form.indexBatchSize
            }
            min={10}
            max={500}
            disabled={form.autoLocalConcurrency}
            onChange={(value) => update('indexBatchSize', value)}
          />
        </div>
      </SettingsSection>

      <SettingsDivider />
      <div className="flex items-center gap-3 pt-4">
        <Button onClick={submit} disabled={save.isPending}>
          {save.isPending ? t('common.saving') : t('settings.searchIndex.save')}
        </Button>
      </div>
    </div>
  );
}
