import { describe, test, expect } from 'vitest';
import { samplingOptions, samplingSupported } from './sampling';

const s = { temperature: 0.3, topP: 0.9, stopSequences: ['END'] };

describe('samplingOptions', () => {
  test('anthropic omits temperature and top_p', () => {
    expect(samplingOptions('anthropic', s)).toEqual({ temperature: undefined, topP: undefined, stopSequences: ['END'] });
  });
  test('openai omits stop sequences', () => {
    expect(samplingOptions('openai', s)).toEqual({ temperature: 0.3, topP: 0.9, stopSequences: [] });
  });
  test('openrouter sends everything', () => {
    expect(samplingOptions('openrouter', s)).toEqual(s);
  });
  test('null settings stay unset', () => {
    expect(samplingOptions('openrouter', { temperature: null, topP: null, stopSequences: [] }))
      .toEqual({ temperature: undefined, topP: undefined, stopSequences: [] });
  });
});

test('samplingSupported', () => {
  expect(samplingSupported('anthropic', 'temperature')).toBe(false);
  expect(samplingSupported('anthropic', 'stopSequences')).toBe(true);
  expect(samplingSupported('unknown', 'topP')).toBe(true);
});
