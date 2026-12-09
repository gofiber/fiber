package fiber

func (app *App) applyNameToRegistration(regID uint64, name string) {
	if regID == 0 {
		return
	}

	app.mutex.Lock()
	named := app.nameRegistrationLocked(regID, name)
	app.mutex.Unlock()

	app.fireOnNameHooks(named)
}

// nameRegistrationLocked names the entries of regID and returns a snapshot of the last for the OnName hooks.
func (app *App) nameRegistrationLocked(regID uint64, name string) *Route {
	named := app.nameRoutesLocked(regID, name)
	if named == nil {
		return nil
	}
	// The names GetRoute looks up are those of the last buildTree, which this is not one of.
	app.routeNames.Store(nil)
	app.bumpRoutesRevision()
	if len(app.hooks.onName) == 0 {
		return nil
	}
	// Snapshot under the lock: the hook runs without it.
	return app.copyRoute(named)
}

func (app *App) fireOnNameHooks(named *Route) {
	if named == nil {
		return
	}
	if err := app.hooks.executeOnNameHooks(named); err != nil {
		panic(err)
	}
}

// nameRoutesLocked names the entries of regID and the auto-HEAD twin of each GET, returning the last named.
func (app *App) nameRoutesLocked(regID uint64, name string) *Route {
	var (
		gets  []*Route
		named *Route
	)
	setName := func(route *Route) {
		route.Name = name
		if route.group != nil {
			route.Name = route.group.name + name
		}
	}
	app.applyToRegIDLocked(regID, func(route *Route) {
		setName(route)
		if route.Method == MethodGet && !route.use {
			gets = append(gets, route)
		}
		named = route
	})
	if len(gets) == 0 {
		return named
	}
	headIndex := app.methodInt(MethodHead)
	if headIndex == -1 {
		return named
	}
	for _, get := range gets {
		if twin := app.autoHeadTwinLocked(headIndex, get); twin != nil {
			twin.Name = get.Name
		}
	}
	return named
}
