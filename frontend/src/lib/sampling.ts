// Sampling parameters each provider's API rejects. Anthropic's API version 2026-10-21 rejects
// temperature and top_p; OpenAI's Responses API has no stop sequences. The Go adapters refuse
// such requests, so the settings panel disables these controls and requests omit them.

export type SamplingParam = 'temperature' | 'topP' | 'stopSequences';

const UNSUPPORTED: Record<string, SamplingParam[]> = {
  anthropic: ['temperature', 'topP'],
  openai: ['stopSequences'],
};

export function samplingSupported(provider: string, param: SamplingParam): boolean {
  return !(UNSUPPORTED[provider] ?? []).includes(param);
}

interface Sampling {
  temperature: number | null;
  topP: number | null;
  stopSequences: string[];
}

// samplingOptions is s's sampling settings, less those provider rejects.
export function samplingOptions(provider: string, s: Sampling) {
  const ok = (p: SamplingParam) => samplingSupported(provider, p);
  return {
    temperature: ok('temperature') ? s.temperature ?? undefined : undefined,
    topP: ok('topP') ? s.topP ?? undefined : undefined,
    stopSequences: ok('stopSequences') ? s.stopSequences : [],
  };
}
