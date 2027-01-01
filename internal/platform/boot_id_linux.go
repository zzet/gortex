package platform

func bootID() (string, error) { return processBootScope() }

func sameBoot(recorded, current string) (bool, error) { return recorded == current, nil }
