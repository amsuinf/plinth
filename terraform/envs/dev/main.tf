terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws        = { source = "hashicorp/aws", version = "~> 5.0" }
    helm       = { source = "hashicorp/helm", version = "~> 2.0" }
    kubernetes = { source = "hashicorp/kubernetes", version = "~> 2.0" }
  }

  # backend "s3" {
  #   bucket         = "your-tfstate-bucket"
  #   key            = "plinth/dev/terraform.tfstate"
  #   region         = "us-east-1"
  #   dynamodb_table = "terraform-locks"
  #   encrypt        = true
  # }
}

provider "aws" {
  region = var.region
}

variable "region" {
  type    = string
  default = "us-east-1"
}

# Dev is deliberately small and cheap.
module "cluster" {
  source = "../../modules/cluster"

  name        = "plinth"
  environment = "dev"
  region      = var.region

  node_instance_types = ["t3.medium"]
  node_min_size       = 1
  node_max_size       = 3
  node_desired_size   = 2
}

# Authenticate the kubernetes/helm providers to the freshly-built cluster.
data "aws_eks_cluster_auth" "this" {
  name = module.cluster.cluster_name
}

provider "kubernetes" {
  host                   = module.cluster.cluster_endpoint
  cluster_ca_certificate = base64decode(module.cluster.cluster_certificate_authority_data)
  token                  = data.aws_eks_cluster_auth.this.token
}

provider "helm" {
  kubernetes {
    host                   = module.cluster.cluster_endpoint
    cluster_ca_certificate = base64decode(module.cluster.cluster_certificate_authority_data)
    token                  = data.aws_eks_cluster_auth.this.token
  }
}

# cert-manager is the one thing plinth genuinely can't run without (the
# admission webhook needs a serving cert), so it's provisioned here as a cluster
# prerequisite. plinth itself is NOT installed by Terraform — that's a GitOps
# concern (kubectl apply -k config/default, or an ArgoCD Application). Keeping
# "what the cluster is" in Terraform and "what runs on it" in git is the same
# separation conveyor uses, and it's the one that scales.
resource "helm_release" "cert_manager" {
  name             = "cert-manager"
  repository       = "https://charts.jetstack.io"
  chart            = "cert-manager"
  version          = "v1.16.2"
  namespace        = "cert-manager"
  create_namespace = true

  set {
    name  = "crds.enabled"
    value = "true"
  }
}

output "configure_kubectl" {
  value = module.cluster.configure_kubectl
}
