#!/usr/bin/env python3
"""离线检查当前发布工作流的结构和关键连接。

静态检查针对已知工作流结构，不能证明任意 shell 命令或第三方 Action 的行为。
"""

import copy
import pathlib
import re
import sys
import unittest

DEPLOY = pathlib.Path(__file__).resolve().parent
ROOT = DEPLOY.parent
sys.path.insert(0, str(DEPLOY))

import release_gate
from test_ci_workflow import parse_workflow_text
from test_release_gate import fixture


def workflow(name):
    path = ROOT / '.github' / 'workflows' / name
    return parse_workflow_text(path.read_text(encoding='utf-8'))


def step(job, name):
    matches = [item for item in job['steps'] if item.get('name') == name]
    if len(matches) != 1:
        raise AssertionError(f'步骤 {name!r} 应出现一次，实际出现 {len(matches)} 次')
    return matches[0]


def normalize(value):
    value = value.strip()
    if value.startswith('${{') and value.endswith('}}'):
        value = value[3:-2]
    return re.sub(r'\s+', '', value)


class ReleaseWorkflowTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.doc = workflow('docker-publish.yml')

    def assert_readiness_contract(self, job):
        expected = ("github.event_name == 'workflow_dispatch' && inputs.action == 'validate' && "
                    "github.ref == 'refs/heads/main' && github.repository == 'leunghope/nectarpush'")
        self.assertEqual(normalize(job['if']), normalize(expected))
        self.assertEqual(set(job), {'name', 'if', 'runs-on', 'permissions', 'steps'})
        self.assertEqual(job['runs-on'], 'ubuntu-latest')
        self.assertEqual(len(job['steps']), 5)
        checkout, begin, check, cleanup, upload = job['steps']
        self.assertEqual(checkout, {'uses': 'actions/checkout@v4', 'with': {'persist-credentials': False}})
        self.assertEqual(begin, {'name': 'Register isolated run',
                                 'run': 'python3 -B scripts/lifecycle.py ci-begin'})
        self.assertEqual(check['name'], 'Verify main release readiness')
        self.assertEqual(set(check), {'name', 'env', 'run'})
        self.assertEqual(cleanup['if'], 'always()')
        self.assertEqual(cleanup['env'], {'NP_JOB_RESULT': '${{ job.status }}'})
        self.assertEqual([line.strip() for line in cleanup['run'].strip().splitlines()], [
            'if [ -n "${NP_RUN_ID:-}" ]; then', 'exec python3 -B scripts/lifecycle.py ci-finish', 'fi',
        ])
        self.assertEqual(upload['if'], 'always()')
        self.assertEqual(upload['uses'], 'actions/upload-artifact@v4')
        self.assertEqual(upload['with']['name'], 'resources-readiness')
        self.assertEqual(upload['with']['path'], '${{ env.NP_RUN_RECORD }}')
        self.assertEqual(upload['with']['if-no-files-found'], 'error')
        self.assertEqual(str(upload['with']['retention-days']), '7')

    def assert_publish_contract(self, doc):
        triggers = doc['on']
        self.assertEqual(set(triggers), {'push', 'workflow_dispatch'})
        self.assertEqual(triggers['push'], {'tags': ['v*']})
        inputs = triggers['workflow_dispatch']['inputs']
        self.assertEqual(inputs['action']['type'], 'choice')
        self.assertEqual(inputs['action']['default'], 'validate')
        self.assertEqual(set(inputs['action']['options']), {'validate', 'publish-image'})
        self.assertIs(inputs['action']['required'], True)
        self.assertEqual(inputs['promote_latest']['type'], 'boolean')
        self.assertIs(inputs['promote_latest']['default'], False)
        self.assertIs(inputs['promote_latest']['required'], True)

        jobs = doc['jobs']
        self.assertEqual(set(jobs), {'readiness', 'preflight', 'validate', 'build', 'merge'})
        self.assert_readiness_contract(jobs['readiness'])
        publish = "github.event_name == 'workflow_dispatch' && inputs.action == 'publish-image'"
        validate = "github.event_name == 'push' || (github.event_name == 'workflow_dispatch' && inputs.action == 'validate')"
        for name in ('preflight', 'build'):
            self.assertEqual(normalize(jobs[name]['if']), normalize(publish))
        self.assertEqual(normalize(jobs['validate']['if']), normalize(validate))
        for name in ('preflight', 'validate'):
            self.assertNotIn('needs', jobs[name])
        self.assertEqual(jobs['build'].get('needs'), ['preflight'])
        self.assertEqual(jobs['merge'].get('needs'), ['build'])
        self.assertNotIn('if', jobs['merge'])
        self.assertEqual(jobs['validate']['permissions'], {'contents': 'read'})
        probe = step(jobs['validate'], 'Verify checkout with the Actions token')
        self.assertEqual(probe, {
            'name': 'Verify checkout with the Actions token',
            'if': "github.repository == 'leunghope/nectarpush'",
            'env': {'GITHUB_TOKEN': '${{ github.token }}'},
            'run': 'python3 -B deploy/release_collect.py --check-contents',
        })
        self.assertEqual(jobs['build']['permissions'], {'contents': 'read', 'packages': 'write'})
        read_permissions = {'contents': 'read', 'actions': 'read', 'checks': 'read',
                            'pull-requests': 'read', 'packages': 'read'}
        for name in ('readiness', 'preflight'):
            self.assertEqual(jobs[name]['permissions'], read_permissions)
        self.assertEqual(jobs['merge']['permissions'], {**read_permissions, 'packages': 'write'})
        for item in jobs['validate']['steps']:
            if 'uses' in item:
                self.assertIn(item['uses'], {'actions/checkout@v4',
                                           'docker/setup-buildx-action@v3',
                                           'docker/build-push-action@v6'})
            self.assertNotRegex(item.get('run', ''), r'(?i)\bdocker\s+(?:push|login)\b|imagetools\s+create')
        for job in jobs.values():
            self.assertNotIn('continue-on-error', job)
            for item in job['steps']:
                self.assertNotIn('continue-on-error', item)
        for name, check_name in (
            ('readiness', 'Verify main release readiness'),
            ('preflight', 'Collect and validate trusted release inputs'),
            ('merge', 'Recheck release inputs immediately before manifest publication'),
        ):
            check = step(jobs[name], check_name)
            args = ' --check-main' if name == 'readiness' else ''
            self.assertEqual(check['run'].strip(), 'python3 -B deploy/release_collect.py' + args)
            self.assertNotIn('if', check)
            self.assertEqual(check['env'], {
                'GITHUB_TOKEN': '${{ github.token }}',
                'NP_BRANCH_PROTECTION_TOKEN': '${{ secrets.NP_BRANCH_PROTECTION_TOKEN }}',
            })
        self.assertEqual(str(doc).count('secrets.NP_BRANCH_PROTECTION_TOKEN'), 3)
        self.assertEqual(str(doc).count('NP_BRANCH_PROTECTION_TOKEN'), 6)
        merge = jobs['merge']
        self.assertLess(merge['steps'].index(step(merge, 'Recheck release inputs immediately before manifest publication')),
                        merge['steps'].index(step(merge, 'Create multi-arch manifest')))

        tags = step(merge, 'Compute tags')['with']['tags'].splitlines()
        latest = [line.strip() for line in tags if re.search(r'value\s*=\s*latest\b', line)]
        self.assertEqual(len(latest), 1)
        self.assertEqual(normalize(latest[0]), normalize(
            "type=raw,value=latest,enable=${{ inputs.promote_latest && startsWith(github.ref, 'refs/tags/v') }}"))

    def test_trigger_permissions_dependencies_and_latest(self):
        self.assert_publish_contract(self.doc)

    def test_metadata_disables_automatic_latest(self):
        metadata = step(self.doc['jobs']['merge'], 'Compute tags')
        self.assertEqual(metadata['uses'], 'docker/metadata-action@v5')
        flavor = metadata['with'].get('flavor', '')
        self.assertIn('latest=false', [normalize(line) for line in flavor.splitlines()])

    def test_native_build_digest_and_readonly_smoke_connections(self):
        jobs = self.doc['jobs']
        expected = {('linux/amd64', 'amd64'), ('linux/arm64', 'arm64')}
        for name in ('validate', 'build'):
            job = jobs[name]
            matrix = job['strategy']['matrix']['include']
            self.assertEqual({(item['platform'], item['arch']) for item in matrix}, expected)
            self.assertEqual(len(matrix), 2)
            self.assertEqual(job['runs-on'], '${{ matrix.runner }}')
            if name == 'validate':
                native = step(job, 'Confirm native architecture')
                smoke = step(job, 'Smoke-test local image')
                build = step(job, 'Build without registry writes')
                self.assertIs(build['with']['push'], False)
                self.assertIs(build['with']['load'], True)
            else:
                native = step(job, 'Check native runner and release version')
                smoke = step(job, 'Verify published digest on native runner')
                build = step(job, 'Build and push by digest')
                self.assertEqual(build['id'], 'build')
                for part in ('push-by-digest=true', 'name-canonical=true', 'push=true'):
                    self.assertIn(part, build['with']['outputs'])
                self.assertEqual(smoke['env']['DIGEST'], '${{ steps.build.outputs.digest }}')
                self.assertIn('${IMAGE_NAME}@${DIGEST}', smoke['run'])
                self.assertIn('docker image inspect', smoke['run'])
                saved = step(job, 'Save digest')['run']
                self.assertIn('${{ steps.build.outputs.digest }}', saved)
                self.assertIn('digests/${{ matrix.arch }}', saved)
                upload = step(job, 'Upload digest')['with']
                self.assertEqual(upload['name'], 'digest-${{ matrix.arch }}')
                self.assertEqual(upload['path'], '${{ env.NP_RUN_WORK }}/digests/*')
                self.assertEqual(upload['if-no-files-found'], 'error')
            self.assertEqual(build['uses'], 'docker/build-push-action@v6')
            self.assertEqual(build['with']['platforms'], '${{ matrix.platform }}')
            self.assertEqual(native['env']['ARCH'], '${{ matrix.arch }}')
            self.assertIn('dpkg --print-architecture', native['run'])
            self.assertEqual(smoke['env']['ARCH'], '${{ matrix.arch }}')
            for part in ('--network none', '--read-only', 'EXPECT_READONLY_ROOT=1',
                         'deploy/test_go_image.sh'):
                self.assertIn(part, smoke['run'])
            self.assertLess(job['steps'].index(build), job['steps'].index(smoke))
        merge = jobs['merge']
        download = step(merge, 'Download digests')
        self.assertEqual(download['uses'], 'actions/download-artifact@v4')
        self.assertEqual(download['with']['pattern'], 'digest-*')
        self.assertEqual(download['with']['path'], '${{ env.NP_RUN_WORK }}/digests')
        self.assertIs(download['with']['merge-multiple'], True)
        manifest = step(merge, 'Create multi-arch manifest')['run']
        recheck = step(merge, 'Recheck release inputs immediately before manifest publication')
        self.assertEqual(merge['steps'].index(recheck) + 1,
                         merge['steps'].index(step(merge, 'Create multi-arch manifest')))
        for part in ('for arch in amd64 arm64', 'digests/$arch',
                     '^sha256:[a-f0-9]{64}$', '"${image}@$digest"',
                     'docker buildx imagetools create', 'steps.meta.outputs.tags'):
            self.assertIn(part, manifest)

    def test_stable_gate_and_ci_regressions_are_connected(self):
        data = fixture()
        self.assertTrue(release_gate.evaluate(data)['eligible'])
        data['tag'] = 'v2.3.4-rc.1'
        data['package_version'] = '2.3.4-rc.1'
        self.assertEqual(release_gate.evaluate(data), {'eligible': False, 'reason': 'invalid_version'})
        collector = (DEPLOY / 'release_collect.py').read_text(encoding='utf-8')
        self.assertIn('release_gate.evaluate(collect(client, env, event, sha, package))', collector)
        self.assertIn('return 0 if result["eligible"] else 1', collector)
        static = workflow('ci.yml')['jobs']['static']
        self.assertIn(static['name'], release_gate.REQUIRED_JOBS)
        check = step(static, 'Release eligibility and collector regression tests')
        self.assertNotIn('if', check)
        self.assertNotIn('continue-on-error', check)
        self.assertIn('set -euo pipefail', check['run'])
        for script in ('test_release_gate.py', 'test_release_collect.py', 'test_release_recovery.py'):
            self.assertRegex(check['run'], rf'(?m)^python3 -B deploy/{re.escape(script)} 2>&1 \| tee -a ')

    def test_no_release_or_git_tag_creation_in_workflow(self):
        for job in self.doc['jobs'].values():
            self.assertNotEqual(job.get('permissions', {}).get('contents'), 'write')
            for item in job['steps']:
                self.assertNotRegex(item.get('uses', '').lower(), r'(?:create|publish)[-_]?(?:release|tag)')
                run = item.get('run', '')
                self.assertNotRegex(run, r'(?im)\b(?:gh\s+release\s+create|git\s+tag|git\s+push|hub\s+release\s+create)\b')
                self.assertNotRegex(run, r'(?i)/git/refs|/releases\b')

    def test_negative_mutations(self):
        mutations = {
            '允许其他分支预检': lambda doc: doc['jobs']['readiness'].update(
                {'if': doc['jobs']['readiness']['if'].replace('refs/heads/main', 'refs/heads/dev')}),
            '允许其他仓库预检': lambda doc: doc['jobs']['readiness'].update(
                {'if': doc['jobs']['readiness']['if'].replace('leunghope/nectarpush', 'other/nectarpush')}),
            '标签推送可以运行预检': lambda doc: doc['jobs']['readiness'].update(
                {'if': doc['jobs']['validate']['if']}),
            '预检获得包写权限': lambda doc: doc['jobs']['readiness']['permissions'].update(packages='write'),
            '预检依赖镜像发布': lambda doc: doc['jobs']['readiness'].update(needs=['merge']),
            '预检跳过核验': lambda doc: step(doc['jobs']['readiness'], 'Verify main release readiness').update(
                {'if': 'false'}),
            '预检使用正式发布入口': lambda doc: step(doc['jobs']['readiness'], 'Verify main release readiness').update(
                run='python3 -B deploy/release_collect.py'),
            '正式发布使用预检入口': lambda doc: step(doc['jobs']['preflight'], 'Collect and validate trusted release inputs').update(
                run='python3 -B deploy/release_collect.py --check-main'),
            '预检失败未清理资源': lambda doc: step(doc['jobs']['readiness'], 'Confirm resource cleanup').update(
                {'if': 'success()'}),
            '正式校验缺少检查读取权限': lambda doc: doc['jobs']['preflight']['permissions'].pop('checks'),
            '清单发布给予 PR 写权限': lambda doc: doc['jobs']['merge']['permissions'].update({'pull-requests': 'write'}),
            '保护令牌暴露给镜像验证': lambda doc: doc['jobs']['validate'].update(
                env={'TOKEN': '${{ secrets.NP_BRANCH_PROTECTION_TOKEN }}'}),
            '保护令牌暴露给构建任务': lambda doc: doc['jobs']['build'].__setitem__(
                'env', {'TOKEN': '${{ secrets.NP_BRANCH_PROTECTION_TOKEN }}'}),
            '缺少 preflight 依赖': lambda doc: doc['jobs']['build'].pop('needs'),
            'latest 默认开启': lambda doc: doc['on']['workflow_dispatch']['inputs']['promote_latest'].__setitem__('default', True),
            'push 可以发布': lambda doc: doc['jobs']['build'].__setitem__('if', "github.event_name == 'push'"),
            'latest 没有选择保护': lambda doc: step(doc['jobs']['merge'], 'Compute tags')['with'].__setitem__('tags', 'type=raw,value=latest'),
        }
        for label, mutate in mutations.items():
            with self.subTest(mutation=label):
                changed = copy.deepcopy(self.doc)
                mutate(changed)
                with self.assertRaises(AssertionError):
                    self.assert_publish_contract(changed)


if __name__ == '__main__':
    unittest.main()
