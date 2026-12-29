import { test, type Locator } from '@playwright/test';

export const exportingEvidence = process.env.NP_EVIDENCE === '1';

/** Keep QA history read-only. Each test owns its files, including retries. */
export function screenshotOptions(name: string, volatileFields: Locator[] = []) {
  return {
    path: test.info().outputPath('screenshots', name),
    animations: 'disabled' as const,
    mask: exportingEvidence ? volatileFields : [],
    maskColor: '#909090',
  };
}
