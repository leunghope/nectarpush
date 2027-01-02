import { describe, expect, it } from 'vitest';
import { messageStatusCommand, messageStatusUrl, pushServiceBase } from './pushExamples';

describe('pushServiceBase', () => {
  it('strips the trailing /push/{username}', () => {
    expect(pushServiceBase('https://push.example.com/push/hope', 'hope')).toBe('https://push.example.com');
  });

  it('keeps a deployment prefix in front of /push', () => {
    expect(pushServiceBase('https://example.com/nectar/push/hope', 'hope')).toBe('https://example.com/nectar');
  });

  it('works without a known username and ignores a trailing slash', () => {
    expect(pushServiceBase('https://example.com/nectar/push/hope/', null)).toBe('https://example.com/nectar');
  });

  it('returns an empty string for an empty endpoint', () => {
    expect(pushServiceBase('', 'hope')).toBe('');
  });
});

describe('messageStatusUrl', () => {
  it('builds the public status endpoint instead of appending to the push path', () => {
    const url = messageStatusUrl({ pushEndpoint: 'https://push.example.com/push/hope', username: 'hope' });
    expect(url).toBe('https://push.example.com/api/messages/{uuid}/status');
    expect(url).not.toContain('/push/');
    expect(url).not.toMatch(/\/api\/messages\/\{uuid\}$/);
  });

  it('keeps the deployment prefix for a sub-path deployment', () => {
    const url = messageStatusUrl({ pushEndpoint: 'https://example.com/nectar/push/hope', username: 'hope' });
    expect(url).toBe('https://example.com/nectar/api/messages/{uuid}/status');
  });
});

describe('messageStatusCommand', () => {
  it('falls back to a curl command when the server provides no status example', () => {
    const command = messageStatusCommand({
      pushEndpoint: 'https://push.example.com/push/hope',
      username: 'hope',
      examples: { curl: 'curl -X POST ...' },
    });
    expect(command).toBe('curl "https://push.example.com/api/messages/{uuid}/status"');
    expect(command).not.toContain('token');
  });

  it('prefers a server-provided status example when present', () => {
    const command = messageStatusCommand({
      pushEndpoint: 'https://push.example.com/push/hope',
      username: 'hope',
      examples: { status: 'curl "https://push.example.com/api/messages/{uuid}/status"' },
    });
    expect(command).toBe('curl "https://push.example.com/api/messages/{uuid}/status"');
  });

  it('returns an empty command when there is no endpoint at all', () => {
    expect(messageStatusCommand({ pushEndpoint: '', username: 'hope' })).toBe('');
  });

  it('never embeds real credentials', () => {
    const command = messageStatusCommand({ pushEndpoint: 'https://push.example.com/push/hope', username: 'hope' });
    expect(command).toContain('{uuid}');
    expect(command).not.toMatch(/[a-f0-9]{32}/);
  });
});
