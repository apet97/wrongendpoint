import type { components } from '../api';
import { Field } from './ui';

type KeyPurpose = components['schemas']['EndpointSecret']['use_class'];

export function EndpointKeyPurpose({ value, onChange }: { value: KeyPurpose; onChange: (value: KeyPurpose) => void }) {
  return (
    <Field label="Key purpose" hint="Use a separate key for tests. Production keys are unavailable to the built-in test signer.">
      {id => (
        <select id={id} className="select" value={value} onChange={event => onChange(event.target.value as KeyPurpose)}>
          <option value="verification_only">Production verification</option>
          <option value="test_signing">Test signing</option>
        </select>
      )}
    </Field>
  );
}
