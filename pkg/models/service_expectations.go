package models

// ServicesDown names the services the deployment needs that have no running
// container.
func (d *Deployment) ServicesDown() []string {
	var down []string
	for _, s := range d.Services {
		if s.RunningReplicas == 0 && d.ServiceRequired(s) {
			down = append(down, s.Name)
		}
	}
	return down
}

// ServiceRequired reports whether the deployment is degraded while the
// service has no running container. Every service is required unless it is
// expected to stop: it runs once, none of its profiles is enabled, it asks
// for no replicas, autoscaling runs it elsewhere, it is asleep, a worker pool
// may scale it to nothing, or its settings allow it to be down.
func (d *Deployment) ServiceRequired(s Service) bool {
	if s.RunsOnce || s.Inactive || s.HandedOff || s.Replicas == 0 {
		return false
	}
	m := d.Metadata
	if m == nil {
		return true
	}
	if m.ServiceSettings[s.Name].AllowDown {
		return false
	}
	if m.ServiceSleepEnabled(s.Name) && m.ServiceSleep[s.Name].Sleeping {
		return false
	}
	for _, p := range m.WorkerPools {
		if p.Type != "" {
			if s.Name == p.Service && p.Min == 0 {
				return false
			}
			continue
		}
		// The first slot is the warm worker that stays up; the rest wake on
		// demand.
		for i, slot := range p.Services {
			if i > 0 && slot == s.Name {
				return false
			}
		}
	}
	return true
}
