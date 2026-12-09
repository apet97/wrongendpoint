import { useGet, type components } from '../api';
import { ErrorState, Field } from './ui';

type Reference = components['schemas']['MappingReference'];

export function MappingPicker({ value, onChange, grouping = false, json = false, disabled = false }: {
  value?: Reference;
  onChange: (value?: Reference) => void;
  grouping?: boolean;
  json?: boolean;
  disabled?: boolean;
}) {
  const mappings = useGet('/mapping-profiles');
  const items = (mappings.data ?? []).filter(item => (!grouping || item.definition.grouping_key) &&
    (!json || item.definition.output_format === 'json'));
  const selected = value ? value.id + ':' + value.revision : '';
  return <>
    <Field label={grouping ? 'Grouping mapping' : 'Input mapping'}>{id =>
      <select id={id} className="select" value={selected} disabled={disabled || mappings.isPending} onChange={event => {
        const chosen = items.find(item => event.target.value === item.id + ':' + item.revision);
        onChange(chosen ? { id: chosen.id, revision: chosen.revision } : undefined);
      }}>
        <option value="">None</option>
        {value && !items.some(item => item.id === value.id && item.revision === value.revision) &&
          <option value={selected}>Current mapping · revision {value.revision}</option>}
        {items.map(item => <option key={item.id} value={item.id + ':' + item.revision}>{item.name} · revision {item.revision}</option>)}
      </select>
    }</Field>
    {mappings.isError && <ErrorState error={mappings.error} />}
  </>;
}
