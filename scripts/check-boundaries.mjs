import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

const publicPlatformPackages = new Set([
  'account',
  'admin',
  'admin/httpapi',
  'application',
  'cache',
  'eligibility',
  'eligibility/httpapi',
  'migrate',
  'module',
  'modulehistory',
  'outbox',
  'policy',
  'policy/httpapi',
  'ratelimit',
  'sdk',
  'sdk/admin',
  'sdk/policy',
  'telemetry',
  'transport',
]);

const domainPackages = new Set(['account', 'admin', 'eligibility', 'module', 'modulehistory', 'policy']);
const infrastructurePackages = new Set(['cache', 'ratelimit', 'telemetry']);

function isHandler(parts) {
  return parts.includes('handler') || parts.includes('httpapi') || parts[0] === 'transport';
}

function isRepository(parts) {
  return parts.includes('repository') || parts.includes('postgres') || parts[0] === 'outbox' || parts[0] === 'migrate';
}

function isUpperRuntime(parts) {
  return parts[0] === 'application' || parts[0] === 'sdk';
}

export function importError(owner, source, target) {
  if (target.startsWith('github.com/StuHelper/stuhelper-') && target !== owner && !target.startsWith(`${owner}/`)) {
    const local = source === owner ? '' : source.slice(owner.length + 1);
    const localParts = local.split('/').filter(Boolean);
    const external = target.split('/').slice(3).join('/');
    if (target === 'github.com/StuHelper/stuhelper-platform/outbox' || target === 'github.com/StuHelper/stuhelper-platform/migrate') {
      const allowed = !isHandler(localParts) && (isRepository(localParts) || localParts[0] === 'bootstrap' || localParts[0] === 'cmd' || localParts[0] === 'examples');
      if (!allowed) return `Non-repository package imports ${external} directly: ${source} -> ${target}`;
      return undefined;
    }
    const framework = target.startsWith('github.com/StuHelper/stuhelper-platform/') && publicPlatformPackages.has(external);
    const contract = /^(api|contracts)(\/|$)/.test(external);
    if (!/^(cmd|examples)\//.test(local)) {
      if (!framework && !contract) return `Cross-module implementation import: ${source} -> ${target}`;
    }
    return undefined;
  }
  if (target === owner || target.startsWith(`${owner}/`)) {
    const fromParts = (source === owner ? '' : source.slice(owner.length + 1)).split('/').filter(Boolean);
    const toParts = (target === owner ? '' : target.slice(owner.length + 1)).split('/').filter(Boolean);
    if (owner === 'github.com/StuHelper/stuhelper-platform' && (toParts[0] === 'outbox' || toParts[0] === 'migrate')) {
      const allowed = !isHandler(fromParts) && !isUpperRuntime(fromParts) && (isRepository(fromParts) || fromParts[0] === 'bootstrap' || fromParts[0] === 'cmd' || fromParts[0] === 'examples');
      if (!allowed) return `Disallowed package imports ${toParts[0]}: ${source} -> ${target}`;
    }
    if (fromParts[0] === 'cmd' || fromParts[0] === 'examples') return undefined;
    const fromDomainOrService = fromParts.includes('service') || (domainPackages.has(fromParts[0]) && !isHandler(fromParts) && !isRepository(fromParts));
    if (owner === 'github.com/StuHelper/stuhelper-platform' && infrastructurePackages.has(fromParts[0]) &&
        !infrastructurePackages.has(toParts[0])) return `Infrastructure depends on a higher layer: ${source} -> ${target}`;
    if (isHandler(fromParts) && isRepository(toParts)) return `Handler bypasses service: ${source} -> ${target}`;
    if (fromDomainOrService && (isHandler(toParts) || isUpperRuntime(toParts))) return `Service depends on handler: ${source} -> ${target}`;
    if (fromDomainOrService && (toParts.includes('postgres') || toParts[0] === 'outbox' || toParts[0] === 'migrate')) return `Service depends on concrete postgres adapter: ${source} -> ${target}`;
    if (isRepository(fromParts) && (isHandler(toParts) || isUpperRuntime(toParts) || toParts.includes('service'))) return `Repository depends on an upper layer: ${source} -> ${target}`;
  }
}

export function check() {
  const env = { ...process.env, GOWORK: 'off' };
  const owner = execFileSync('go', ['list', '-m'], { env, encoding: 'utf8' }).trim();
  const packages = execFileSync('go', ['list', '-f', '{{.ImportPath}} {{join .Imports " "}}', './...'], { env, encoding: 'utf8' });
  const errors = packages.trim().split('\n').flatMap(line => {
    const [source, ...imports] = line.trim().split(' ');
    return imports.map(target => importError(owner, source, target)).filter(Boolean);
  });
  if (errors.length) throw new Error(errors.join('\n'));
  console.log('PASS: module and layer import boundaries');
}
if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try { check(); } catch (error) { console.error(error.message); process.exitCode = 1; }
}
