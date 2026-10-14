import assert from 'node:assert/strict'
import { test } from 'node:test'
import { runningContainers, routeHasRunningTarget } from '../src/visibility.ts'
import type { ContainerInfo, RouteInfo } from '../src/types.ts'

const container = (id: string, state: string, project = 'example', service = 'web'): ContainerInfo => ({ id, name: `${project}-${service}-${id}`, state, project, service, image: 'example/web', ports: [], networks: [], hasTraefikRules: false })
const route = (value: Partial<RouteInfo> = {}): RouteInfo => ({ id: 'web', project: 'example', service: 'web', protocol: 'http', port: 80, enabled: true, tls: false, redirectHttps: false, ...value })

test('only running containers contribute to groups, counts and destinations', () => {
  const visible = runningContainers([container('one', 'running'), container('two', 'exited'), container('three', 'paused', 'other'), container('four', 'created', '')])
  assert.deepEqual(visible.map(c => c.id), ['one'])
  assert.deepEqual([...new Set(visible.map(c => c.project))], ['example'])
})

test('a route disappears with its last running replica and reappears without changing configuration', () => {
  const configured = route()
  const snapshot = JSON.stringify(configured)
  assert.equal(routeHasRunningTarget(configured, [container('one', 'exited'), container('two', 'running')]), true)
  assert.equal(routeHasRunningTarget(configured, [container('one', 'exited'), container('two', 'paused')]), false)
  assert.equal(routeHasRunningTarget(configured, []), false)
  assert.equal(routeHasRunningTarget(configured, [container('new', 'running')]), true)
  assert.equal(JSON.stringify(configured), snapshot)
})

test('standalone routes match container names, IDs and ID prefixes, and pending routes with running targets remain visible', () => {
  const c = container('1234567890', 'running', '', '')
  for (const target of [c.name, c.id, '123456']) assert.equal(routeHasRunningTarget(route({ project: undefined, service: undefined, container: target, status: 'pending' }), [c]), true)
  assert.equal(routeHasRunningTarget(route({ project: undefined, service: undefined, container: 'unknown' }), [c]), false)
  assert.equal(routeHasRunningTarget(route(), [container('one', 'running', 'other')]), false)
})
