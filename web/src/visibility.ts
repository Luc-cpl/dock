import type { ContainerInfo, RouteInfo } from './types'

export const runningContainers = (containers: ContainerInfo[]) => containers.filter(c => c.state === 'running')

export const routeHasRunningTarget = (route: RouteInfo, containers: ContainerInfo[]) => containers.some(c =>
  c.state === 'running' && (route.container
    ? c.name === route.container || c.id === route.container || c.id.startsWith(route.container)
    : c.project === route.project && c.service === route.service))
